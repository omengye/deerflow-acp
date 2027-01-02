package tests

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/internal/testutil"
)

// Build only when a subprocess test actually runs. Each invocation still has
// its own process, data directory and workspace. Keep the three-minute build limit.
var executableDir string
var buildACP = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "deerflow-acp-test-*")
	if err != nil {
		return "", err
	}
	executableDir = dir
	bin := filepath.Join(dir, "deerflow-acp-go")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	build := exec.CommandContext(ctx, "go", "build", "-p=2", "-o", bin, "./cmd/deerflow-acp-go")
	build.Dir = ".."
	if output, err := build.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build ACP executable: %w\n%s", err, output)
	}
	return bin, nil
})

func acpExecutable(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("subprocess integration")
	}
	bin, err := buildACP()
	if err != nil {
		t.Fatal(err)
	}
	return bin
}

const mcpFixtureArg = "--acp-client-mcp-fixture"

func TestMain(m *testing.M) {
	// A fixture subprocess speaks MCP on stdio. It is not a passing test
	// when the suite is invoked normally.
	if len(os.Args) == 2 && os.Args[1] == mcpFixtureArg && os.Getenv("ACP_MCP_FIXTURE") == "1" {
		if err := runClientMCPFixture(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	code := m.Run()
	if executableDir != "" {
		if err := testutil.RemoveAfterExit(executableDir, os.RemoveAll); err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 1
		}
	}
	os.Exit(code)
}
