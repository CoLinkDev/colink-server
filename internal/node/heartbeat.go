package node

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

type HeartbeatClient struct {
	coordinatorURL  string
	token           string
	request         HeartbeatRequest
	keys            *KeyStore
	interval        time.Duration
	timeout         time.Duration
	httpClient      *http.Client
	onKeys          func(map[string]ed25519.PublicKey)
	onCancellations func([]TunnelCancellation)
	mu              sync.Mutex
	sendMu          sync.Mutex
}

func NewHeartbeatClient(coordinatorURL, token string, request HeartbeatRequest, keys *KeyStore, interval, timeout time.Duration) *HeartbeatClient {
	return &HeartbeatClient{
		coordinatorURL: strings.TrimRight(coordinatorURL, "/"), token: token,
		request: request, keys: keys, interval: interval, timeout: timeout, httpClient: http.DefaultClient,
	}
}

func (c *HeartbeatClient) SetHTTPClient(client *http.Client) {
	if client != nil {
		c.httpClient = client
	}
}

func (c *HeartbeatClient) SetKeyUpdate(callback func(map[string]ed25519.PublicKey)) {
	c.onKeys = callback
}

func (c *HeartbeatClient) SetCancellationUpdate(callback func([]TunnelCancellation)) {
	c.onCancellations = callback
}

func (c *HeartbeatClient) Update(state string, load Load) {
	c.mu.Lock()
	c.request.State = state
	c.request.Load = load
	c.mu.Unlock()
}

func (c *HeartbeatClient) Run(ctx context.Context) {
	_ = c.Send(ctx)
	ticker := time.NewTicker(c.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = c.Send(ctx)
		}
	}
}

func (c *HeartbeatClient) Send(parent context.Context) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	c.mu.Lock()
	request := c.request
	c.mu.Unlock()
	request.KeysRevision, _ = c.keys.Snapshot()

	payload, err := json.Marshal(request)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, c.timeout)
	defer cancel()
	deadline := time.Now().Add(c.timeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.coordinatorURL+"/internal/nodes/v1/heartbeat", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	response, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		return &HTTPStatusError{StatusCode: response.StatusCode}
	}
	var result HeartbeatResponse
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&result); err != nil {
		return fmt.Errorf("decode heartbeat response: %w", err)
	}
	if ctx.Err() != nil || !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	if err := c.keys.ReplaceEncoded(result.KeysRevision, result.Keys); err != nil {
		return fmt.Errorf("apply heartbeat key set: %w", err)
	}
	if c.onKeys != nil {
		_, keys := c.keys.Snapshot()
		c.onKeys(keys)
	}
	if c.onCancellations != nil && len(result.Cancellations) > 0 {
		c.onCancellations(result.Cancellations)
		c.mu.Lock()
		c.request.CancelledTunnelIDs = c.request.CancelledTunnelIDs[:0]
		for _, cancellation := range result.Cancellations {
			c.request.CancelledTunnelIDs = append(c.request.CancelledTunnelIDs, cancellation.TunnelID)
		}
		c.mu.Unlock()
	} else {
		c.mu.Lock()
		c.request.CancelledTunnelIDs = nil
		c.mu.Unlock()
	}
	return nil
}

func (c *HeartbeatClient) SendUsage(ctx context.Context, event UsageEvent) error {
	c.mu.Lock()
	event.NodeID = c.request.NodeID
	c.mu.Unlock()
	payload, err := json.Marshal(event)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.coordinatorURL+"/internal/nodes/v1/usage", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	response, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	if response.StatusCode != http.StatusNoContent {
		return &HTTPStatusError{StatusCode: response.StatusCode}
	}
	return nil
}
