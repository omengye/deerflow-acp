package harness

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// The CLI may be provided as a path under active_version_dir or built
// from that directory. Track each binding through both signature checks
// and link resolution. Arbitrary JS, pipelines and writes never match.
var (
	egoPath    = regexp.MustCompile(`(?i)^'[a-z]:\\users\\[\p{L}0-9_. -]+\\\.local\\share\\ego\\active_version_dir(\\ego-browser\.exe)?'$`)
	egoRoot    = regexp.MustCompile(`(?i)^'[a-z]:\\program files\\citro labs\\ego(?: lite)?\\application'$`)
	egoPin     = regexp.MustCompile(`^'[a-fA-F0-9]{40}'$`)
	egoFailure = regexp.MustCompile(`\{[ \t]*throw[ \t]+'[a-zA-Z0-9 ._-]+'[ \t]*\}$`)
	egoPadding = regexp.MustCompile(`[ \t]*([=;{},])[ \t]*`)
	egoSpaces  = regexp.MustCompile(`[ \t]+`)
	egoName    = regexp.MustCompile(`(?i)^\$(?:ego)?(?:link|cli|exe|thumb|thumbprint|initial|sig2?|chain|resolved|item|next|final|root|rootitem)$`)
	egoOutput  = regexp.MustCompile(`^'ego[-_][a-zA-Z0-9_-]{1,64}\.(?:txt|md)'$`)
)

type egoChecks struct {
	lines []string
	bound map[string]string
}

func (g *egoChecks) peek() string {
	if len(g.lines) == 0 {
		return ""
	}
	return g.lines[0]
}

func (g *egoChecks) take(statement string) bool {
	if len(g.lines) == 0 || g.lines[0] != statement {
		return false
	}
	g.lines = g.lines[1:]
	return true
}

// A variable can be reused for a second executable or signature, but it
// cannot switch roles (e.g. overwrite the expected thumbprint).
func (g *egoChecks) bind(role, expression string) string {
	name, rhs, ok := strings.Cut(g.peek(), "=")
	if !ok || !egoName.MatchString(name) || rhs != expression {
		return ""
	}
	key := strings.ToLower(name)
	if prior := g.bound[key]; prior != "" && prior != role {
		return ""
	}
	g.bound[key] = role
	g.lines = g.lines[1:]
	return name
}

func (g *egoChecks) literal(role string, re *regexp.Regexp) (string, string) {
	_, rhs, _ := strings.Cut(g.peek(), "=")
	if !re.MatchString(rhs) {
		return "", ""
	}
	return g.bind(role, rhs), rhs
}

func (g *egoChecks) signature(exe, thumb string) bool {
	sig := g.bind("sig", "Get-AuthenticodeSignature -LiteralPath "+exe)
	return exe != "" && sig != "" && g.take("if("+sig+".Status -ne 'Valid' -or "+sig+".SignerCertificate.Thumbprint -cne "+thumb+"){throw}")
}

func (g *egoChecks) resolve(chain string) bool {
	resolved := g.bind("resolved", "$false")
	if chain == "" || resolved == "" || !g.take("for($i=0;$i -lt 8;$i++){") {
		return false
	}
	item := g.bind("item", "Get-Item -LiteralPath "+chain+" -Force")
	next := g.bind("next", "@("+item+".Target)[0]")
	return item != "" && next != "" &&
		g.take("if(-not "+item+".LinkType -and -not "+next+"){"+resolved+"=$true;break}") &&
		g.take("if(-not "+next+"){throw}") && g.take(chain+"="+next) && g.take("}") &&
		g.take("if(-not "+resolved+"){throw}")
}

func (g *egoChecks) directory(chain, root string) string {
	path := chain
	// The compact form checks the root inline after resolving the last link.
	if !g.take("if((Get-Item -LiteralPath " + root + " -Force).LinkType){throw}") {
		final := g.bind("final", "Get-Item -LiteralPath "+chain+" -Force")
		base := g.bind("base", "Get-Item -LiteralPath "+root+" -Force")
		if final == "" || base == "" || !g.take("if("+final+".LinkType -or -not "+final+".PSIsContainer -or "+base+".LinkType){throw}") {
			return ""
		}
		path = final + ".FullName"
	}
	if !g.take(`if(-not [string]::Equals([IO.Path]::GetDirectoryName(` + path + `.TrimEnd('\')),` + root + `,[StringComparison]::OrdinalIgnoreCase)){throw}`) {
		return ""
	}
	return path
}

type egoProbe struct {
	thumbprint string
	writes     []DocumentAccess
}

// Output operands are single-component, workspace-relative text filenames.
// Do not follow a pre-existing link or write to a special file implicitly.
func (p egoProbe) safeOutputs(cwd string) bool {
	for _, a := range p.writes {
		if cwd == "" || !filepath.IsLocal(a.Path) || a.sensitive(cwd) {
			return false
		}
		info, err := os.Lstat(filepath.Join(cwd, a.Path))
		if !os.IsNotExist(err) && (err != nil || !info.Mode().IsRegular()) {
			return false
		}
	}
	return true
}

func parseEgoProbe(cmd string) (egoProbe, bool) {
	if len(cmd) > 8192 || !strings.Contains(cmd, "ego-browser.exe") || strings.ContainsAny(cmd, "\x00\x60") ||
		strings.Contains(cmd, "..") || sensitiveResource.MatchString(cmd) {
		return egoProbe{}, false
	}
	g := egoChecks{bound: map[string]string{}}
	for _, line := range strings.Split(strings.ReplaceAll(cmd, "\r\n", "\n"), "\n") {
		line = strings.Trim(line, " \t")
		if line == "" {
			continue
		}
		// Only normalize guard syntax. Keep command payloads and output
		// statements verbatim, including all quoting and redirections.
		if !strings.HasPrefix(line, "&") && !strings.HasPrefix(line, "[IO.File]") && !strings.HasPrefix(line, "Write-Output") {
			line = egoFailure.ReplaceAllString(line, "{throw}")
			line = egoSpaces.ReplaceAllString(egoPadding.ReplaceAllString(line, "$1"), " ")
			line = strings.Replace(line, "if (", "if(", 1)
			line = strings.Replace(line, "for (", "for(", 1)
		}
		g.lines = append(g.lines, line)
	}
	g.take("$ErrorActionPreference='Stop'")
	_, first, _ := strings.Cut(g.peek(), "=")
	match := egoPath.FindStringSubmatch(first)
	if match == nil {
		return egoProbe{}, false
	}
	var link, initial, root string
	if match[1] != "" {
		initial = g.bind("exe", first)
		link = "Split-Path " + initial
	} else {
		link = g.bind("link", first)
		if link == "" {
			return egoProbe{}, false
		}
	}
	root, _ = g.literal("root", egoRoot)
	thumb, pin := g.literal("pin", egoPin)
	if match[1] == "" {
		initial = g.bind("exe", "Join-Path "+link+" 'ego-browser.exe'")
	}
	if thumb == "" || !g.signature(initial, thumb) {
		return egoProbe{}, false
	}
	chain := g.bind("chain", link)
	if !g.resolve(chain) {
		return egoProbe{}, false
	}
	if root == "" {
		root, _ = g.literal("root", egoRoot)
	}
	if root == "" {
		return egoProbe{}, false
	}
	path := g.directory(chain, root)
	if path == "" {
		return egoProbe{}, false
	}
	exe := g.bind("exe", "Join-Path "+path+" 'ego-browser.exe'")
	if !g.signature(exe, thumb) {
		return egoProbe{}, false
	}
	probe := egoProbe{thumbprint: pin[1 : len(pin)-1]}
	for _, line := range g.lines {
		switch {
		case line == `Write-Output "CLI=`+exe+`"`, line == "(Get-Location).Path", line == "& "+exe+" skill":
			continue
		case strings.HasPrefix(line, "& "+exe+" nodejs -e "):
			js := strings.TrimPrefix(line, "& "+exe+" nodejs -e ")
			if len(js) < 2 || (js[0] != '"' && js[0] != '\'') || js[0] != js[len(js)-1] ||
				strings.TrimSuffix(js[1:len(js)-1], ";") != "console.log(JSON.stringify(await listTaskSpaces()))" {
				return egoProbe{}, false
			}
		default:
			target := strings.TrimPrefix(line, "[IO.File]::WriteAllText((Join-Path (Get-Location) ")
			if target != line && strings.HasSuffix(target, "),"+exe+")") {
				target = strings.TrimSuffix(target, "),"+exe+")")
			} else {
				target = strings.TrimPrefix(line, "& "+exe+" skill 2>&1 | Out-File -LiteralPath ")
				if target == line || !strings.HasSuffix(target, " -Encoding utf8") {
					return egoProbe{}, false
				}
				target = strings.TrimSuffix(target, " -Encoding utf8")
			}
			if !egoOutput.MatchString(target) {
				return egoProbe{}, false
			}
			probe.writes = append(probe.writes, DocumentAccess{Path: target[1 : len(target)-1], Write: true})
		}
	}
	return probe, true
}

// IsProbeSignerThumbprint distinguishes the public signer identifier of
// an entirely recognized bootstrap from arbitrary opaque text. Callers
// must still check the original arguments for bound credentials.
func IsProbeSignerThumbprint(cmd, value string) bool {
	if len(value) != 40 {
		return false
	}
	probe, ok := parseEgoProbe(cmd)
	return ok && probe.thumbprint == value
}
