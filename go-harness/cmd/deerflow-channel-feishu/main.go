package main

import (
	"context"
	"os"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
	"github.com/omengye/deerflow-acp/go-harness/internal/feishu"
)

func main() {
	// The official SDK's dispatcher writes a startup banner before its logger
	// can be configured. Reserve the original stdout exclusively for RPC.
	protocolOut := os.Stdout
	os.Stdout = os.Stderr
	plugin := feishu.NewPlugin()
	err := channelproto.Serve(context.Background(), os.Stdin, protocolOut, plugin)
	plugin.Close()
	if err != nil {
		os.Exit(1)
	}
}
