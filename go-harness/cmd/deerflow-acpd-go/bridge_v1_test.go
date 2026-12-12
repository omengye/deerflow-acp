package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/internal/localhost"
)

// Call finish after the final RPC. The Bridge may still be forwarding
// notifications. Waiting before draining stdout can deadlock on a full OS pipe.
func startV1Proxy(t *testing.T, ctx context.Context, proxy *exec.Cmd) (*rpcClient, func() int64) {
	t.Helper()
	in, err := proxy.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := proxy.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var diagnostics bytes.Buffer
	proxy.Stderr = &diagnostics
	proxy.Env = append(proxy.Environ(), "DEER_FLOW_ACP_PROXY_TRACE=1")
	proxy.WaitDelay = 3 * time.Second
	if err := proxy.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if proxy.ProcessState == nil {
			_ = in.Close()
			_ = proxy.Process.Kill()
			_ = proxy.Wait()
			t.Logf("Bridge stopped before shutdown: test_ctx=%v stderr=%q", ctx.Err(), diagnostics.String())
		}
	})
	finish := func() int64 {
		t.Helper()
		start := time.Now()
		deadline, _ := ctx.Deadline()
		// Give the Bridge's own 3s grace time to report an error. Keep the
		// enclosing test deadline and bound the stdout read independently.
		shutdown, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		done := make(chan struct{})
		abort := context.AfterFunc(shutdown, func() {
			defer close(done)
			_ = proxy.Process.Kill()
			_ = out.Close()
		})
		closeErr := in.Close()
		closed := time.Now()
		n, drainErr := io.Copy(io.Discard, out)
		drained := time.Now()
		waitErr := proxy.Wait()
		finished := time.Now()
		if !abort() {
			<-done
		}
		if closeErr != nil || drainErr != nil || waitErr != nil || shutdown.Err() != nil {
			t.Fatalf("Bridge proxy shutdown: test_remaining=%v test_ctx=%v shutdown_ctx=%v stdin_close=(%v, %v) stdout_drain=(%d bytes, %v, %v) wait=(%v, %v) stderr=%q",
				deadline.Sub(start), ctx.Err(), shutdown.Err(), closed.Sub(start), closeErr,
				n, drained.Sub(closed), drainErr, finished.Sub(drained), waitErr, diagnostics.String())
		}
		return n
	}
	return &rpcClient{in: in, out: json.NewDecoder(out)}, finish
}

func TestExistingRustBridgeV1Shutdown(t *testing.T) {
	bridge := os.Getenv("DEERFLOW_TEST_BRIDGE")
	if testing.Short() || bridge == "" {
		t.Skip("set DEERFLOW_TEST_BRIDGE to a built binary")
	}
	bridge = copyPortableBinary(t, bridge, t.TempDir(), filepath.Base(bridge))
	launch := func(t *testing.T, serve func(context.Context, io.ReadCloser, io.WriteCloser) error) (context.Context, *exec.Cmd) {
		t.Helper()
		dir := t.TempDir()
		config := filepath.Join(dir, "config.yaml")
		if err := os.WriteFile(config, []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
		host, err := localhost.New(localhost.Config{RuntimeDir: dir, ConfigPath: config, ServeACP: serve})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := host.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := host.Close(); err != nil {
				t.Error(err)
			}
		})
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		t.Cleanup(cancel)
		cmd := exec.CommandContext(ctx, bridge, "--protocol", "v1", "--no-auto-start", "--config", config, "--runtime-dir", dir)
		return ctx, cmd
	}

	t.Run("drain tail before daemon cleanup finishes", func(t *testing.T) {
		tail := []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"text":"` + strings.Repeat("x", 256<<10) + "\"}}\n")
		ctx, cmd := launch(t, func(ctx context.Context, in io.ReadCloser, out io.WriteCloser) error {
			var request rpcFrame
			if err := json.NewDecoder(in).Decode(&request); err != nil {
				return err
			}
			if err := json.NewEncoder(out).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": struct{}{}}); err != nil {
				return err
			}
			// Send more than an OS pipe can hold, only after the client's FIN.
			if _, err := io.Copy(io.Discard, in); err != nil {
				return err
			}
			if _, err := out.Write(tail); err != nil {
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
			<-ctx.Done() // Block cleanup until the test has observed proxy exit.
			return nil
		})
		client, finish := startV1Proxy(t, ctx, cmd)
		client.success(t, "initialize", map[string]any{"protocolVersion": 1})
		if got := finish(); got < int64(len(tail)) {
			t.Fatalf("lost trailing output: drained %d, expected at least %d bytes", got, len(tail))
		}
	})

	t.Run("daemon closes while stdin is open", func(t *testing.T) {
		ctx, cmd := launch(t, func(context.Context, io.ReadCloser, io.WriteCloser) error { return nil })
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		defer w.Close()
		cmd.Stdin = r
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("daemon EOF should end the proxy: err=%v ctx=%v output=%q", err, ctx.Err(), out)
		}
	})

	for _, tc := range []struct {
		name        string
		blockOutput bool
	}{
		{"daemon withholds EOF", false},
		{"client leaves stdout unread", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cmd := launch(t, func(ctx context.Context, in io.ReadCloser, out io.WriteCloser) error {
				if _, err := io.Copy(io.Discard, in); err != nil {
					return err
				}
				if tc.blockOutput {
					_, err := out.Write(bytes.Repeat([]byte("x"), 1<<20))
					return err
				}
				<-ctx.Done()
				return nil
			})
			if tc.blockOutput {
				// Intentionally keep a real pipe open without any reader.
				r, w, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer r.Close()
				defer w.Close()
				cmd.Stdout = w
			}
			var diagnostics bytes.Buffer
			cmd.Stderr = &diagnostics
			err := cmd.Run()
			if err == nil || ctx.Err() != nil || !strings.Contains(diagnostics.String(), "ACP v1 shutdown timed out") {
				t.Fatalf("expected Bridge shutdown deadline: err=%v ctx=%v stderr=%q", err, ctx.Err(), diagnostics.String())
			}
		})
	}
}
