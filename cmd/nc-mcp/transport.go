package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gstenzel/nextcloud_mcp/internal/app"
)

const exappSocket = "/tmp/exapp.sock"

type transportOptions struct {
	getenv     func(string) string
	socketPath string
	tempDir    string
	certDir    string
	listenUnix func(string) (net.Listener, error)
	command    func(context.Context, string) *exec.Cmd
}

func defaultTransportOptions() transportOptions {
	return transportOptions{
		getenv: os.Getenv, socketPath: exappSocket, tempDir: "/tmp", certDir: "/certs/frp", listenUnix: unixListener,
		command: func(ctx context.Context, config string) *exec.Cmd {
			cmd := exec.CommandContext(ctx, "/usr/local/bin/frpc", "-c", config)
			// FRP gets its credentials from the private configuration file and
			// does not need the ExApp's other environment secrets.
			cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin"}
			return cmd
		},
	}
}

// startTransport uses plain TCP for manual/Docker Socket Proxy registration,
// or HaRP's FRP client plus a private Unix socket when HP_SHARED_KEY is present.
// The error channel reports unexpected child exit; it is nil in TCP mode.
func startTransport(ctx context.Context, cfg app.Config, logger *slog.Logger) (net.Listener, func() error, <-chan error, error) {
	return startTransportWith(ctx, cfg, logger, defaultTransportOptions())
}

func startTransportWith(ctx context.Context, cfg app.Config, logger *slog.Logger, options transportOptions) (net.Listener, func() error, <-chan error, error) {
	if options.getenv("HP_SHARED_KEY") == "" {
		listener, err := net.Listen("tcp", cfg.ListenAddr)
		if err != nil {
			return nil, nil, nil, err
		}
		var once sync.Once
		var closeErr error
		closeTransport := func() error {
			once.Do(func() { closeErr = closeListener(listener) })
			return closeErr
		}
		return listener, closeTransport, nil, nil
	}

	configuration, err := frpConfiguration(cfg, options)
	if err != nil {
		return nil, nil, nil, err
	}
	privateDir, err := os.MkdirTemp(options.tempDir, "nc-mcp-frp-")
	if err != nil {
		return nil, nil, nil, errors.New("create private FRP configuration directory")
	}
	configPath := filepath.Join(privateDir, "frpc.toml")
	if err := os.WriteFile(configPath, []byte(configuration), 0600); err != nil {
		_ = os.RemoveAll(privateDir)
		return nil, nil, nil, errors.New("write private FRP configuration")
	}
	listener, err := options.listenUnix(options.socketPath)
	if err != nil {
		_ = os.RemoveAll(privateDir)
		return nil, nil, nil, err
	}
	childCtx, stop := context.WithCancel(ctx)
	cmd := options.command(childCtx, configPath)
	// Do not forward FRP logs: startup/configuration errors can contain token
	// material. Report only process failure, independently of its output.
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	if err := cmd.Start(); err != nil {
		stop()
		_ = closeListener(listener)
		_ = os.RemoveAll(privateDir)
		return nil, nil, nil, errors.New("start FRP client (check /usr/local/bin/frpc)")
	}
	errorsCh := make(chan error, 1)
	done := make(chan struct{})
	var closing atomic.Bool
	go func() {
		_ = cmd.Wait()
		if childCtx.Err() == nil && !closing.Load() {
			errorsCh <- errors.New("FRP client exited unexpectedly")
		}
		close(done)
	}()
	var once sync.Once
	var closeErr error
	closeTransport := func() error {
		once.Do(func() {
			closing.Store(true)
			stop()
			closeErr = closeListener(listener)
			<-done // Reap the child before removing its configuration.
			closeErr = errors.Join(closeErr, os.RemoveAll(privateDir))
		})
		return closeErr
	}
	go func() {
		select {
		case <-ctx.Done():
		case <-done:
		}
		_ = closeTransport()
	}()
	logger.Info("HaRP transport started", "socket", options.socketPath)
	return listener, closeTransport, errorsCh, nil
}

func closeListener(listener net.Listener) error {
	err := listener.Close()
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func unixListener(path string) (net.Listener, error) {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, errors.New("ExApp socket path already exists and is not a socket")
		}
		conn, dialErr := net.DialTimeout("unix", path, 200*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			return nil, errors.New("ExApp socket already has a listener")
		}
		if !errors.Is(dialErr, syscall.ECONNREFUSED) {
			return nil, errors.New("cannot establish whether ExApp socket is stale")
		}
		current, statErr := os.Lstat(path)
		if statErr != nil || current.Mode()&os.ModeSocket == 0 || !os.SameFile(info, current) {
			return nil, errors.New("ExApp socket changed while checking it")
		}
		if err := os.Remove(path); err != nil {
			return nil, errors.New("remove stale ExApp socket")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("inspect ExApp socket")
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen on ExApp socket: %w", err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		_ = listener.Close()
		return nil, errors.New("restrict ExApp socket permissions")
	}
	return listener, nil
}

func frpConfiguration(cfg app.Config, options transportOptions) (string, error) {
	address, key := options.getenv("HP_FRP_ADDRESS"), options.getenv("HP_SHARED_KEY")
	if !frpHostOK(address) {
		return "", errors.New("HP_FRP_ADDRESS must be a hostname or IP without a port")
	}
	serverPort, err := portNumber(options.getenv("HP_FRP_PORT"))
	if err != nil {
		return "", errors.New("HP_FRP_PORT must be a port number")
	}
	_, port, err := net.SplitHostPort(cfg.ListenAddr)
	if err != nil {
		return "", errors.New("invalid ExApp listen address")
	}
	if explicit := options.getenv("APP_PORT"); explicit != "" {
		port = explicit
	}
	appPort, err := portNumber(port)
	if err != nil {
		return "", errors.New("APP_PORT must be a port number")
	}
	if !appIDOK(cfg.AppAPI.AppID) {
		return "", errors.New("invalid APP_ID for FRP proxy")
	}
	if len(key) == 0 || len(key) > 4096 || !utf8.ValidString(key) || strings.ContainsFunc(key, func(c rune) bool {
		return unicode.IsControl(c) && !strings.ContainsRune("\b\t\n\f\r", c)
	}) {
		return "", errors.New("invalid HP_SHARED_KEY")
	}
	var config strings.Builder
	fmt.Fprintf(&config, "serverAddr = %s\nserverPort = %d\nloginFailExit = false\n", strconv.Quote(address), serverPort)
	if info, err := os.Stat(options.certDir); err == nil {
		if !info.IsDir() {
			return "", errors.New("FRP certificate path must be a directory")
		}
		for _, name := range []string{"client.crt", "client.key", "ca.crt"} {
			info, err := os.Stat(filepath.Join(options.certDir, name))
			if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
				return "", errors.New("FRP TLS requires client.crt, client.key and ca.crt")
			}
		}
		config.WriteString("transport.tls.enable = true\n")
		fmt.Fprintf(&config, "transport.tls.certFile = %s\ntransport.tls.keyFile = %s\ntransport.tls.trustedCaFile = %s\ntransport.tls.serverName = \"harp.nc\"\n",
			strconv.Quote(filepath.Join(options.certDir, "client.crt")), strconv.Quote(filepath.Join(options.certDir, "client.key")), strconv.Quote(filepath.Join(options.certDir, "ca.crt")))
	} else if errors.Is(err, os.ErrNotExist) {
		config.WriteString("transport.tls.enable = false\n")
	} else {
		return "", errors.New("inspect FRP TLS configuration")
	}
	fmt.Fprintf(&config, "metadatas.token = %s\n\n[[proxies]]\nremotePort = %d\ntype = \"tcp\"\nname = %s\n[proxies.plugin]\ntype = \"unix_domain_socket\"\nunixPath = %s\n",
		strconv.Quote(key), appPort, strconv.Quote(cfg.AppAPI.AppID), strconv.Quote(options.socketPath))
	return config.String(), nil
}

func portNumber(value string) (int, error) {
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 || n > 65535 {
		return 0, errors.New("invalid port")
	}
	return n, nil
}

func frpHostOK(value string) bool {
	if net.ParseIP(value) != nil {
		return true
	}
	if value == "" || len(value) > 253 {
		return false
	}
	for _, label := range strings.Split(strings.TrimSuffix(value, "."), ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-') {
				return false
			}
		}
	}
	return true
}

func appIDOK(value string) bool {
	if value == "" || len(value) > 64 {
		return false
	}
	for _, c := range value {
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func probeHeartbeat(cfg app.Config) error {
	return probeHeartbeatWith(cfg, os.Getenv("HP_SHARED_KEY") != "", exappSocket)
}

func probeHeartbeatWith(cfg app.Config, harp bool, socketPath string) error {
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	var address string
	if harp {
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
		}
		address = "unix.invalid"
	} else {
		host, port, err := net.SplitHostPort(cfg.ListenAddr)
		if err != nil {
			return errors.New("invalid heartbeat address")
		}
		if host == "" || host == "0.0.0.0" {
			host = "127.0.0.1"
		} else if host == "::" {
			host = "::1"
		}
		address = net.JoinHostPort(host, port)
	}
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Get("http://" + address + "/heartbeat")
	if err != nil {
		return errors.New("heartbeat unavailable")
	}
	defer response.Body.Close()
	var result struct {
		Status string `json:"status"`
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 257))
	if err != nil || len(body) > 256 || response.StatusCode != http.StatusOK || json.Unmarshal(body, &result) != nil || result.Status != "ok" {
		return errors.New("heartbeat failed")
	}
	return nil
}
