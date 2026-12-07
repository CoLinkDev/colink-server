package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"colink-server/internal/app"
	"colink-server/internal/config"
	"colink-server/internal/node"
	"colink-server/internal/tunnel/relay"
	"colink-server/internal/tunnel/token"
)

var buildVersion = "dev"

func main() {
	cfg, err := config.Load()
	if err != nil {
		panic(err)
	}
	if err := cfg.ValidateTunnelNode(); err != nil {
		panic(err)
	}
	log, err := app.NewLogger(cfg.Server.Mode)
	if err != nil {
		panic(err)
	}
	defer log.Sync()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, cfg, log); err != nil {
		log.Fatal("tunnel node stopped", zap.Error(err))
	}
}

func run(ctx context.Context, cfg *config.Config, log *zap.Logger) error {
	nodeID := uuid.NewString()
	baseURL, err := node.NormalizeBaseURL(cfg.Node.PublicURL)
	if err != nil {
		return err
	}
	keys := node.NewKeyStore(nil)
	verifier, err := token.NewVerifier(nil, nodeID)
	if err != nil {
		return err
	}
	var location *node.Location
	if cfg.Node.Location != nil {
		location = &node.Location{Latitude: cfg.Node.Location.Latitude, Longitude: cfg.Node.Location.Longitude}
	}
	heartbeat := node.NewHeartbeatClient(cfg.Node.CoordinatorURL, cfg.Node.Token, node.HeartbeatRequest{
		NodeID: nodeID, Kind: node.KindTunnel, BaseURL: baseURL, Protocols: []string{node.ProtocolV1},
		State: node.StateActive, BuildVersion: buildVersion, MaxTunnels: int64(cfg.Node.MaxTunnels), Location: location,
	}, keys, node.HeartbeatInterval, node.HeartbeatTimeout)
	// Redirects must never change the authority supplying trusted verification keys.
	heartbeat.SetHTTPClient(&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }})
	heartbeat.SetKeyUpdate(verifier.ReplaceKeys)
	reporter := node.NewReliableUsageReporter(heartbeat, node.HeartbeatTimeout)
	relayServer := relay.NewServer(verifier, reporter)
	heartbeat.SetCancellationUpdate(func(cancellations []node.TunnelCancellation) {
		for _, cancellation := range cancellations {
			relayServer.Cancel(cancellation.TunnelID, cancellation.RetainUntil)
		}
	})
	server := &http.Server{Addr: cfg.Node.ListenAddr, Handler: relayServer.Handler(), ReadHeaderTimeout: 10 * time.Second}
	background, stop := context.WithCancel(context.Background())
	defer stop()
	go reporter.Run(background)
	go heartbeat.Run(background)
	go func() {
		ticker := time.NewTicker(node.HeartbeatInterval)
		defer ticker.Stop()
		previous, at := relayServer.TransferredBytes(), time.Now()
		for {
			select {
			case <-background.Done():
				return
			case now := <-ticker.C:
				transferred := relayServer.TransferredBytes()
				state := node.StateActive
				if relayServer.Draining() {
					state = node.StateDraining
				}
				heartbeat.Update(state, node.Load{ActiveTunnels: relayServer.ActiveTunnels(), EgressBPS: int64(float64(transferred-previous) / now.Sub(at).Seconds())})
				previous, at = transferred, now
			}
		}
	}()
	errorsCh := make(chan error, 1)
	go func() { errorsCh <- server.ListenAndServe() }()
	log.Info("tunnel node started", zap.String("publicUrl", baseURL), zap.String("nodeId", nodeID), zap.String("address", cfg.Node.ListenAddr), zap.String("buildVersion", buildVersion))
	select {
	case err := <-errorsCh:
		return fmt.Errorf("listen: %w", err)
	case <-ctx.Done():
	}
	relayServer.BeginDrain(cfg.Node.DrainGrace)
	heartbeat.Update(node.StateDraining, node.Load{ActiveTunnels: relayServer.ActiveTunnels()})
	_ = heartbeat.Send(background)
	deadline := time.NewTimer(cfg.Node.DrainGrace + token.RetentionMargin)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
wait:
	for {
		select {
		case <-deadline.C:
			break wait
		case <-ticker.C:
			if relayServer.OpenTunnels() == 0 && reporter.Pending() == 0 {
				break wait
			}
		}
	}
	shutdown, cancel := context.WithTimeout(context.Background(), node.HeartbeatTimeout)
	defer cancel()
	if err := server.Shutdown(shutdown); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
