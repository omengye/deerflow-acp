package client

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/internal/acp/protocol"
	"github.com/omengye/deerflow-acp/go-harness/internal/sandbox"
)

type ProbeResult struct {
	Version int `json:"protocolVersion"`
	Info    struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"agentInfo"`
	Capabilities struct {
		LoadSession bool `json:"loadSession"`
	} `json:"agentCapabilities"`
}

// Probe only initializes a process. It never creates a conversation or sends a prompt.
func Probe(ctx context.Context, cfg Config, workspace string) (result ProbeResult, err error) {
	if err := validate(cfg, workspace, "", "initialize"); err != nil {
		return result, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.Command(cfg.Command, cfg.Args...)
	cmd.Dir, cmd.Env = processDirectory(workspace), agentEnvironment(cfg.Env, cfg.Network)
	tree, err := sandbox.PrepareOwnedProcess(cmd)
	if err != nil {
		return result, err
	}
	defer tree.Close()
	in, err := cmd.StdinPipe()
	if err != nil {
		return result, err
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return result, err
	}
	defer out.Close()
	if err = cmd.Start(); err != nil {
		return result, err
	}
	if err = tree.Attach(cmd); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return result, err
	}
	peer := protocol.NewPeer(out, in, nil, protocol.Options{MaxFrameBytes: 1 << 20})
	done := make(chan struct{})
	go func() { defer close(done); _ = peer.Serve(ctx) }()
	defer func() {
		_ = peer.Close()
		stopped := make(chan error, 1)
		go func() { stopped <- tree.Terminate() }()
		_ = cmd.Wait()
		err = errors.Join(err, <-stopped)
		<-done
	}()
	return initializeAgent(ctx, peer)
}

func initializeAgent(ctx context.Context, peer *protocol.Peer) (result ProbeResult, err error) {
	if err := peer.Call(ctx, "initialize", map[string]any{"protocolVersion": 1, "clientInfo": map[string]string{"name": "deerflow-go", "version": "0.1.0-dev"}, "clientCapabilities": map[string]any{}}, &result); err != nil {
		return result, err
	}
	if result.Version != 1 {
		return result, fmt.Errorf("external agent protocol version %d is unsupported", result.Version)
	}
	return result, nil
}
