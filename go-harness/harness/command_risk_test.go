package harness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Fixture only. Nothing in these tests invokes the browser or a shell.
const signedBrowserProbe = `$ErrorActionPreference='Stop'
$egoLink='C:\Users\tester\.local\share\ego\active_version_dir'
$egoRoot='C:\Program Files\Citro Labs\ego lite\Application'
$egoThumb='0123456789ABCDEF0123456789ABCDEF01234567'
$egoInitial=Join-Path $egoLink 'ego-browser.exe'
$egoSig=Get-AuthenticodeSignature -LiteralPath $egoInitial
if($egoSig.Status -ne 'Valid' -or $egoSig.SignerCertificate.Thumbprint -cne $egoThumb){throw 'CLI signature mismatch'}
$egoChain=$egoLink
$egoResolved=$false
for($i=0;$i -lt 8;$i++){
$egoItem=Get-Item -LiteralPath $egoChain -Force
$egoNext=@($egoItem.Target)[0]
if(-not $egoItem.LinkType -and -not $egoNext){$egoResolved=$true;break}
if(-not $egoNext){throw 'Missing reparse target'}
$egoChain=$egoNext
}
if(-not $egoResolved){throw 'Unresolved path'}
$egoFinal=Get-Item -LiteralPath $egoChain -Force
$egoRootItem=Get-Item -LiteralPath $egoRoot -Force
if($egoFinal.LinkType -or -not $egoFinal.PSIsContainer -or $egoRootItem.LinkType){throw 'Unexpected install directory'}
if(-not [string]::Equals([IO.Path]::GetDirectoryName($egoFinal.FullName.TrimEnd('\')),$egoRoot,[StringComparison]::OrdinalIgnoreCase)){throw 'Unexpected install root'}
$egoExe=Join-Path $egoFinal.FullName 'ego-browser.exe'
$egoSig2=Get-AuthenticodeSignature -LiteralPath $egoExe
if($egoSig2.Status -ne 'Valid' -or $egoSig2.SignerCertificate.Thumbprint -cne $egoThumb){throw 'Resolved CLI signature mismatch'}
Write-Output "CLI=$egoExe"
& $egoExe nodejs -e "console.log(JSON.stringify(await listTaskSpaces()))"
& $egoExe skill`

func TestInstallMetadataRisk(t *testing.T) {
	cwd := t.TempDir()
	for _, tc := range []struct{ cmd, want string }{
		{signedBrowserProbe, RiskLow},
		{strings.ReplaceAll(signedBrowserProbe, "\n", "\r\n"), RiskLow},
		{strings.ReplaceAll(signedBrowserProbe, "){throw", ") { throw"), RiskLow},
		{strings.ReplaceAll(signedBrowserProbe, "$egoSig2=Get", "\n   $egoSig2 = Get"), RiskLow},
		{`Get-AuthenticodeSignature -LiteralPath 'C:\Program Files\Vendor\App.exe'`, RiskLow},
		{"$root='C:\\Program Files\\Vendor'\nGet-Item -LiteralPath $root -Force", RiskLow},
		{`$dir = "C:\Program Files\Vendor"; Test-Path $dir; Get-Item -LiteralPath $dir`, RiskLow},
		{`$profile = 'C:\Program Files\App'; Test-Path $profile`, RiskHigh},
		{`$dir = 'C:\Program Files\App'; Test-Path $another`, RiskHigh},
		{`$dir = 'C:\Program Files\App'; Test-Path $dir; git push`, RiskHigh},
		{`Get-Item "C:\Program Files\$(Write-Output test)"`, RiskHigh},
		{`Get-Item -LiteralPath 'C:\Program Files\Vendor\.env'`, RiskHigh},
		{`Get-Item -LiteralPath 'C:\Program Files\..\Windows'`, RiskHigh},
		{"$root='C:\\Program Files\\Vendor'\nSet-Content $root test", RiskHigh},
		{signedBrowserProbe + "\nSet-Content -Path $egoRoot -Value bad", RiskHigh},
		{signedBrowserProbe + "; git push", RiskHigh},
		{strings.Replace(signedBrowserProbe, "listTaskSpaces()", "doSomethingElse()", 1), RiskHigh},
		{strings.Replace(signedBrowserProbe, "egoSig2.Status -ne", "egoSig2.Status -eq", 1), RiskHigh},
		{strings.Replace(signedBrowserProbe, "ego-browser.exe", "other.exe", 1), RiskHigh},
		{strings.Replace(signedBrowserProbe, "tester", "test’; other; ‘x", 1), RiskHigh},
		{strings.Replace(signedBrowserProbe, `-e "console`, `-e 'console`, 1), RiskHigh},
		{strings.Replace(signedBrowserProbe, "CLI signature mismatch", "x'; Write-Output bad; '", 1), RiskHigh},
		{`nodejs -e "console.log(1)"`, RiskHigh},
	} {
		for _, tool := range []string{"execute", "bash"} {
			field := "script"
			if tool == "bash" {
				field = "command"
			}
			p := documentRequest(tool, field, tc.cmd)
			for _, risk := range []func(PermissionRequest, string, PermissionAction) string{ToolRisk, TeamToolRisk} {
				if got := risk(p, cwd, ""); got != tc.want {
					t.Fatalf("%s got %s want %s for %.90s", tool, got, tc.want, tc.cmd)
				}
				if risk(p, cwd, PermissionActionAsk) != RiskHigh {
					t.Fatal("ignored ask")
				}
			}
		}
	}
}

func TestEgoProbeDocumentPolicy(t *testing.T) {
	raw, err := os.ReadFile("testdata/ego_cli_probe.txt")
	if err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	probe := strings.ReplaceAll(string(raw), "\r\n", "\n")
	for _, text := range []string{probe, strings.ReplaceAll(probe, "$cli", "$egoExe"), strings.ReplaceAll(probe, "\n", "\r\n")} {
		p := documentRequest("execute", "script", text)
		refs := p.DocumentAccesses()
		if len(refs) != 2 || refs[0] != (DocumentAccess{"ego-cli-path.txt", true}) || refs[1] != (DocumentAccess{"ego-guide.md", true}) {
			t.Fatal("missing output targets", refs)
		}
		if ToolRisk(p, cwd, "") != RiskLow || TeamToolRisk(p, cwd, "") != RiskLow || ToolRisk(p, cwd, PermissionActionAsk) != RiskHigh {
			t.Fatal("unexpected probe risk")
		}
		for _, ref := range refs {
			rules := PermissionRuleSet{{Tool: "write_file", PathPattern: ref.Path, Action: PermissionActionDeny}}
			if a, _, _ := rules.Evaluate(p, cwd); a != PermissionActionDeny {
				t.Fatalf("ignored restriction on %s", ref.Path)
			}
		}
	}
	for _, pair := range [][2]string{
		{"$sig.Status -ne", "$sig.Status -eq"},
		{"$chain=$next", "$chain=$root"},
		{"$thumb =", "$cli ="},
		{"$cli=Join-Path", "$other=Join-Path"},
		{"$chain.TrimEnd", "$root.TrimEnd"},
		{"ego-cli-path.txt", "../outside.txt"},
		{"ego-guide.md", "ego-run.ps1"},
		{"ego-guide.md", "config.md"},
		{"2>&1", "2>file"},
		{"listTaskSpaces()", "runOtherCode()"},
		{"-Encoding utf8", "-Encoding utf8; git push"},
	} {
		s := strings.Replace(probe, pair[0], pair[1], 1)
		if s == probe || ToolRisk(documentRequest("bash", "command", s), cwd, "") != RiskHigh {
			t.Errorf("unsafe change: %q", pair)
		}
	}
	if err := os.Mkdir(filepath.Join(cwd, "ego-guide.md"), 0700); err != nil {
		t.Fatal(err)
	}
	if ToolRisk(documentRequest("execute", "script", probe), cwd, "") != RiskHigh {
		t.Fatal("non-regular metadata destination automatically approved")
	}
}

func TestStructuredExecuteRisk(t *testing.T) {
	cwd := t.TempDir()
	for _, tc := range []struct{ args, want string }{
		{`{"executable":"git","args":["status","--short"]}`, RiskLow},
		{`{"executable":"C:\\Program Files\\Go\\bin\\go.exe","args":["test","./..."]}`, RiskLow},
		{`{"executable":"/usr/bin/git","args":["diff","--stat"]}`, RiskLow},
		{`{"executable":"cat","args":["README.md"]}`, RiskLow},
		{`{"executable":"cat","args":[".env"]}`, RiskHigh},
		{`{"executable":"cat","args":["../outside"]}`, RiskHigh},
		{`{"executable":"git","args":["status --short"]}`, RiskHigh},
		{`{"executable":"git","args":["push","origin","main"]}`, RiskHigh},
		{`{"executable":"git","args":["status","--exec-path=tmp"]}`, RiskHigh},
		{`{"executable":"go","args":["test","-exec","run"]}`, RiskHigh},
		{`{"executable":"bash","args":["-c","echo hi"]}`, RiskHigh},
		{`{"executable":"node","args":["-e","a()"]}`, RiskHigh},
		{`{"executable":"unknown","args":[]}`, RiskHigh},
		{`{"executable":"git","args":["status"],"script":"echo ok"}`, RiskHigh},
		{`{"executable":"git","args":["status"],"args":["log"]}`, RiskHigh},
		{`{"executable":"git","args":["status",null]}`, RiskHigh},
		{`{"executable":"git","args":["status"],"secrets":{"A":"B"}}`, RiskHigh},
	} {
		p := PermissionRequest{ToolName: "execute", TrustedBuiltin: true, Arguments: json.RawMessage(tc.args)}
		if got := ToolRisk(p, cwd, ""); got != tc.want || TeamToolRisk(p, cwd, "") != tc.want {
			t.Errorf("got %s want %s for %s", got, tc.want, tc.args)
		}
	}
	rules := PermissionRuleSet{{Action: PermissionActionDeny, Tool: "execute", CommandPrefix: "git status"}}
	p := PermissionRequest{ToolName: "execute", TrustedBuiltin: true, Arguments: json.RawMessage(`{"executable":"git","args":["status"]}`)}
	if a, _, _ := rules.Evaluate(p, cwd); a != PermissionActionDeny {
		t.Fatal("argv lost command restriction")
	}
	p.Arguments = json.RawMessage(`{"executable":"C:\\Program Files\\Git\\git.exe","args":["status","-s"]}`)
	for _, tool := range []string{"execute", "bash"} {
		p.ToolName, rules[0].Tool = tool, tool
		for _, action := range []PermissionAction{PermissionActionDeny, PermissionActionAsk} {
			rules[0].Action = action
			if a, _, _ := rules.Evaluate(p, cwd); a != action {
				t.Fatalf("absolute executable lost %s restriction for %s", action, tool)
			}
		}
		rules[0].Action = PermissionActionAllow
		if _, _, ok := rules.Evaluate(p, cwd); ok {
			t.Fatal("basename broadened an allow rule")
		}
	}
}
