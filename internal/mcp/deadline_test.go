package mcp

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestCancelledCallDoesNotWaitForSharedClient(t *testing.T) {
	c := &Client{busy: make(chan struct{}, 1)}
	if err := c.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer c.release()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := c.callTool(ctx, "echo", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unexpected error %v", err)
	}
}

func TestSSEReconnectOutlivesCallContext(t *testing.T) {
	c, err := newClient(context.Background(), "test", ServerConfig{Type: "sse", URL: startTestMCPServer(t) + "/sse"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	err = c.reconnect(ctx)
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	next, stop := context.WithTimeout(context.Background(), 2*time.Second)
	defer stop()
	res, err := c.callTool(next, "echo", map[string]any{"message": "alive"})
	if err != nil || res.Content != "echo: alive" {
		t.Fatalf("response %v, error %v", res, err)
	}
}
