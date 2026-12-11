package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gstenzel/nextcloud_mcp/internal/app"
	"github.com/gstenzel/nextcloud_mcp/internal/appapi"
)

func testTransportOptions(t *testing.T) (app.Config, transportOptions, map[string]string) {
	t.Helper()
	root := t.TempDir()
	env := map[string]string{"HP_SHARED_KEY": "test-secret", "HP_FRP_ADDRESS": "harp.example", "HP_FRP_PORT": "8782", "APP_PORT": "8080"}
	options := transportOptions{
		getenv: func(key string) string { return env[key] }, socketPath: filepath.Join(root, "exapp.sock"),
		tempDir: root, certDir: filepath.Join(root, "certs"), listenUnix: unixListener,
	}
	cfg := app.Config{ListenAddr: "127.0.0.1:8080", AppAPI: appapi.Config{AppID: "nc_mcp"}}
	return cfg, options, env
}

func TestFRPConfigurationEscapesTokenAndRequiresCompleteTLS(t *testing.T) {
	t.Parallel()
	cfg, options, env := testTransportOptions(t)
	env["HP_SHARED_KEY"] = "secret\"\n[[proxies]]\nremotePort=1\\$(ignored)"
	config, err := frpConfiguration(cfg, options)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(config, "\n[[proxies]]\n") != 1 || !strings.Contains(config, "transport.tls.enable = false\n") {
		t.Fatal("token injected FRP sections")
	}
	for _, line := range strings.Split(config, "\n") {
		if literal, ok := strings.CutPrefix(line, "metadatas.token = "); ok {
			value, err := strconv.Unquote(literal)
			if err != nil || value != env["HP_SHARED_KEY"] {
				t.Fatal("token was changed or not safely quoted")
			}
		}
	}
	if err := os.Mkdir(options.certDir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := frpConfiguration(cfg, options); err == nil {
		t.Fatal("partial TLS setup silently downgraded")
	}
	for _, name := range []string{"client.crt", "client.key", "ca.crt"} {
		if err := os.WriteFile(filepath.Join(options.certDir, name), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	config, err = frpConfiguration(cfg, options)
	if err != nil || !strings.Contains(config, "transport.tls.enable = true\n") || !strings.Contains(config, `transport.tls.serverName = "harp.nc"`) {
		t.Fatal("TLS configuration missing")
	}
}

func TestFRPRejectsInvalidEnvironment(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ field, value string }{
		{"HP_FRP_ADDRESS", "http://harp.example"}, {"HP_FRP_ADDRESS", "host:8080"},
		{"HP_FRP_ADDRESS", "host\n[[proxies]]"}, {"HP_FRP_PORT", "70000"},
		{"HP_FRP_PORT", ""}, {"APP_PORT", "-1"}, {"HP_SHARED_KEY", "secret\x00"},
	} {
		t.Run(test.field+"="+strconv.Quote(test.value), func(t *testing.T) {
			cfg, options, env := testTransportOptions(t)
			env[test.field] = test.value
			if _, err := frpConfiguration(cfg, options); err == nil {
				t.Fatal("invalid environment accepted")
			}
		})
	}
	cfg, options, _ := testTransportOptions(t)
	cfg.AppAPI.AppID = "app\"\n[[proxies]]"
	if _, err := frpConfiguration(cfg, options); err == nil {
		t.Fatal("invalid APP_ID accepted")
	}
}

func TestUnixListenerPreservesExistingFilesAndActiveSockets(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "exapp.sock")
	if err := os.WriteFile(path, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := unixListener(path); err == nil {
		t.Fatal("overwrote a regular file")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "keep" {
		t.Fatal("existing file was modified")
	}
	link := filepath.Join(root, "symlink.sock")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := unixListener(link); err == nil {
		t.Fatal("accepted a symlink socket path")
	}
	path = filepath.Join(root, "valid.sock")
	first, err := unixListener(path)
	if err != nil {
		skipUnsupportedUnix(t, err)
		t.Fatal(err)
	}
	defer first.Close()
	if _, err := unixListener(path); err == nil {
		t.Fatal("replaced an active listener")
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("socket is not private")
	}
	server := heartbeatServer(t, first)
	defer server.Close()
	if err := probeHeartbeatWith(app.Config{}, true, path); err != nil {
		t.Fatal("Unix heartbeat failed", err)
	}
	first.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := unixListener(path)
	if err != nil {
		t.Fatal("stale socket prevented restart", err)
	}
	_ = restarted.Close()
}

func TestTCPTransportAndHeartbeat(t *testing.T) {
	t.Parallel()
	cfg, options, env := testTransportOptions(t)
	env["HP_SHARED_KEY"] = ""
	cfg.ListenAddr = "127.0.0.1:0"
	listener, closeTransport, childErrors, err := startTransportWith(t.Context(), cfg, slog.New(slog.DiscardHandler), options)
	if err != nil || childErrors != nil {
		t.Fatal("TCP mode should not start a child", err)
	}
	defer closeTransport()
	cfg.ListenAddr = listener.Addr().String()
	server := heartbeatServer(t, listener)
	defer server.Close()
	if err := probeHeartbeatWith(cfg, false, "unused"); err != nil {
		t.Fatal(err)
	}
	if err := closeTransport(); err != nil {
		t.Fatal(err)
	}
	if err := closeTransport(); err != nil {
		t.Fatal("TCP cleanup not idempotent", err)
	}
}

func heartbeatServer(t *testing.T, listener net.Listener) *http.Server {
	t.Helper()
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/heartbeat" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected heartbeat request")
		}
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	})}
	go func() { _ = server.Serve(listener) }()
	return server
}

func TestFRPChildCancellationAndPrivateConfiguration(t *testing.T) {
	t.Parallel()
	cfg, options, _ := testTransportOptions(t)
	// Process supervision is independent of AF_UNIX availability in restricted
	// executors. The real Unix listener/heartbeat has its own integration test.
	options.listenUnix = tcpTransportFixture
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var configFile string
	options.command = func(ctx context.Context, path string) *exec.Cmd {
		configFile = path
		cmd := exec.CommandContext(ctx, executable, "-test.run=^TestFRPHelperProcess$")
		cmd.Env = []string{"NCMCP_TRANSPORT_TEST_HELPER=wait"}
		return cmd
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	listener, closeTransport, childErrors, err := startTransportWith(ctx, cfg, slog.New(slog.DiscardHandler), options)
	if err != nil {
		skipUnsupportedUnix(t, err)
		t.Fatal(err)
	}
	defer closeTransport()
	if info, err := os.Stat(configFile); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("FRP configuration is not private")
	}
	if info, err := os.Stat(filepath.Dir(configFile)); err != nil || info.Mode().Perm() != 0700 {
		t.Fatal("FRP configuration directory is not private")
	}
	server := heartbeatServer(t, listener)
	defer server.Close()
	cfg.ListenAddr = listener.Addr().String()
	if err := probeHeartbeatWith(cfg, false, "unused"); err != nil {
		t.Fatal("heartbeat failed", err)
	}
	cancel()
	if err := closeTransport(); err != nil {
		t.Fatal(err)
	}
	if err := closeTransport(); err != nil {
		t.Fatal("FRP cleanup not idempotent", err)
	}
	if _, err := os.Stat(configFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("FRP config survived cleanup")
	}
	if _, err := os.Lstat(options.socketPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("socket survived cleanup")
	}
	select {
	case err := <-childErrors:
		t.Fatal("normal cancellation reported as child failure", err)
	default:
	}
}

func TestFRPUnexpectedChildExitIsReported(t *testing.T) {
	t.Parallel()
	cfg, options, _ := testTransportOptions(t)
	options.listenUnix = tcpTransportFixture
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	options.command = func(ctx context.Context, _ string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, executable, "-test.run=^TestFRPHelperProcess$")
		cmd.Env = []string{"NCMCP_TRANSPORT_TEST_HELPER=exit"}
		return cmd
	}
	_, closeTransport, childErrors, err := startTransportWith(t.Context(), cfg, slog.New(slog.DiscardHandler), options)
	if err != nil {
		skipUnsupportedUnix(t, err)
		t.Fatal(err)
	}
	defer closeTransport()
	select {
	case err := <-childErrors:
		if err == nil || !strings.Contains(err.Error(), "FRP client exited") {
			t.Fatal("missing sanitized child failure", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("child exit was not reported")
	}
}

func TestFRPMissingBinaryCleansUp(t *testing.T) {
	t.Parallel()
	cfg, options, _ := testTransportOptions(t)
	options.listenUnix = tcpTransportFixture
	var path string
	options.command = func(ctx context.Context, config string) *exec.Cmd {
		path = config
		return exec.CommandContext(ctx, filepath.Join(options.tempDir, "does-not-exist"))
	}
	_, _, _, err := startTransportWith(t.Context(), cfg, slog.New(slog.DiscardHandler), options)
	if err == nil {
		t.Fatal("missing binary accepted")
	}
	if path == "" {
		skipUnsupportedUnix(t, err)
		t.Fatal("failed before invoking child", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("startup failure leaked private config")
	}
	if _, err := os.Lstat(options.socketPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("startup failure left a socket")
	}
}

func tcpTransportFixture(_ string) (net.Listener, error) {
	return net.Listen("tcp", "127.0.0.1:0")
}

func skipUnsupportedUnix(t *testing.T, err error) {
	t.Helper()
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EAFNOSUPPORT) || errors.Is(err, syscall.ENOSYS) {
		t.Skip("execution environment forbids Unix sockets:", err)
	}
}

func TestFRPHelperProcess(t *testing.T) {
	switch os.Getenv("NCMCP_TRANSPORT_TEST_HELPER") {
	case "exit":
		os.Exit(3)
	case "wait":
		for {
			time.Sleep(time.Second)
		}
	}
}
