// tunnel-interop is a local test tool. Neither production image includes it.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"colink-server/internal/tunnel/interop"
)

func main() {
	fixture := flag.String("fixture", "", "output path for the single-use JSON fixture (required)")
	requesterTLSRole := flag.String("requester-tls-role", "client", "requester TLS role: client or server")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		cancel()
	}()
	if err := interop.Run(ctx, *fixture, *requesterTLSRole, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "tunnel-interop:", err)
		os.Exit(1)
	}
}
