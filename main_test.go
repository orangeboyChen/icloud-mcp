package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestServer(t *testing.T) {
	if os.Getenv("MCP_TEST_CHILD") == "yes" {
		main()
		return
	}
	t.Setenv("DATABASE_URL", "")
	if serve(t.Context(), ":0") == nil {
		t.Fatal("accepted missing credentials")
	}
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_URL to run the HTTP entry point")
	}
	t.Setenv("DATABASE_URL", dsn)
	t.Setenv("INGEST_API_KEY", "synthetic-ingest-key-for-tests")
	t.Setenv("MCP_API_KEY", "synthetic-mcp-read-key-for-tests")
	if serve(t.Context(), "invalid") == nil {
		t.Fatal("accepted an invalid listen address")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	t.Setenv("LISTEN_ADDR", addr)
	ctx, stop := context.WithTimeout(t.Context(), 15*time.Second)
	defer stop()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestServer$")
	cmd.Env = append(os.Environ(), "MCP_TEST_CHILD=yes")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	for ctx.Err() == nil {
		resp, err := http.Get("http://" + addr + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode != 204 {
				t.Fatal("health check failed")
			}
			if err = cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			if err = cmd.Wait(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Fatal(err)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("server did not start")
}
