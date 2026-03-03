package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

type config struct {
	listenAddr   string
	upstreamAddr string

	caFile      string
	clientCert  string
	clientKey   string
	serverName  string
	dialTimeout time.Duration
	logLevel    string
	logFile     string
	showVersion bool
}

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

var appLogger = slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
	Level: slog.LevelInfo,
}))

func parseLogLevel(raw string) (slog.Level, error) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "DEBUG":
		return slog.LevelDebug, nil
	case "INFO", "":
		return slog.LevelInfo, nil
	case "WARN", "WARNING":
		return slog.LevelWarn, nil
	case "ERROR":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, fmt.Errorf("invalid log level %q (use DEBUG|INFO|WARN|ERROR)", raw)
	}
}

func configureLogging(cfg config) (func(), error) {
	level, err := parseLogLevel(cfg.logLevel)
	if err != nil {
		return nil, err
	}

	out := io.Writer(os.Stdout)
	if strings.TrimSpace(cfg.logFile) == "" {
		handler := slog.NewTextHandler(out, &slog.HandlerOptions{
			Level: level,
		})
		appLogger = slog.New(handler)
		slog.SetDefault(appLogger)
		return func() {}, nil
	}

	f, err := os.OpenFile(cfg.logFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, fmt.Errorf("opening log file %q: %w", cfg.logFile, err)
	}
	handler := slog.NewTextHandler(f, &slog.HandlerOptions{
		Level: level,
	})
	appLogger = slog.New(handler)
	slog.SetDefault(appLogger)

	return func() {
		_ = f.Close()
	}, nil
}

func fatalf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	appLogger.Error(msg)
	os.Exit(1)
}

func main() {
	cfg := parseFlags()
	closeLog, err := configureLogging(cfg)
	if err != nil {
		fatalf("failed to configure logging: %v", err)
	}
	defer closeLog()

	tlsCfg, err := loadTLSConfig(cfg)
	if err != nil {
		fatalf("failed to load TLS config: %v", err)
	}

	ln, err := net.Listen("tcp", cfg.listenAddr)
	if err != nil {
		fatalf("failed to listen on %s: %v", cfg.listenAddr, err)
	}
	defer ln.Close()

	appLogger.Info("MLLP proxy listening",
		"listen", cfg.listenAddr,
		"upstream", cfg.upstreamAddr,
		"serverName", cfg.serverName)

	// Graceful shutdown handling
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		s := <-sigCh
		appLogger.Info("shutdown signal received", "signal", s.String())
		cancel()
		_ = ln.Close() // this will unblock Accept
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				appLogger.Info("listener closed, shutting down")
				return
			default:
				appLogger.Warn("accept error", "error", err)
				continue
			}
		}

		go handleConn(ctx, conn, cfg, tlsCfg)
	}
}

func parseFlags() config {
	var cfg config
	flag.StringVar(&cfg.listenAddr, "listen", "",
		"local listen address for plain MLLP (e.g. 127.0.0.1:6660)")
	flag.StringVar(&cfg.upstreamAddr, "upstream", "",
		"upstream MLLP server address using mTLS (host:port)")

	flag.StringVar(&cfg.caFile, "ca", "",
		"CA certificate file used to verify upstream server")
	flag.StringVar(&cfg.clientCert, "cert", "",
		"client certificate for mTLS")
	flag.StringVar(&cfg.clientKey, "key", "",
		"client private key for mTLS")
	flag.StringVar(&cfg.serverName, "servername", "",
		"TLS ServerName/SNI for upstream")

	var dialTimeoutSec int
	flag.IntVar(&dialTimeoutSec, "dial-timeout", 10,
		"upstream dial timeout in seconds")
	flag.StringVar(&cfg.logLevel, "log-level", "INFO",
		"log verbosity (DEBUG, INFO, WARN, ERROR)")
	flag.StringVar(&cfg.logFile, "log-file", "",
		"log file path (defaults to stdout)")
	flag.BoolVar(&cfg.showVersion, "version", false,
		"print version information and exit")

	flag.Parse()

	if cfg.showVersion {
		fmt.Printf("version=%s commit=%s date=%s\n", version, commit, date)
		os.Exit(0)
	}

	cfg.dialTimeout = time.Duration(dialTimeoutSec) * time.Second

	missing := make([]string, 0, 6)
	if strings.TrimSpace(cfg.listenAddr) == "" {
		missing = append(missing, "-listen")
	}
	if strings.TrimSpace(cfg.upstreamAddr) == "" {
		missing = append(missing, "-upstream")
	}
	if strings.TrimSpace(cfg.caFile) == "" {
		missing = append(missing, "-ca")
	}
	if strings.TrimSpace(cfg.clientCert) == "" {
		missing = append(missing, "-cert")
	}
	if strings.TrimSpace(cfg.clientKey) == "" {
		missing = append(missing, "-key")
	}
	if strings.TrimSpace(cfg.serverName) == "" {
		missing = append(missing, "-servername")
	}
	if len(missing) > 0 {
		fatalf("missing required flag(s): %s", strings.Join(missing, ", "))
	}

	return cfg
}

func loadTLSConfig(cfg config) (*tls.Config, error) {
	// Load client certificate
	cert, err := tls.LoadX509KeyPair(cfg.clientCert, cfg.clientKey)
	if err != nil {
		return nil, fmt.Errorf("loading client cert/key: %w", err)
	}

	// Load root CA
	caPEM, err := os.ReadFile(cfg.caFile)
	if err != nil {
		return nil, fmt.Errorf("reading CA file: %w", err)
	}

	rootCAs := x509.NewCertPool()
	if !rootCAs.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("failed to append CA certs from %s", cfg.caFile)
	}

	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		RootCAs:      rootCAs,
		MinVersion:   tls.VersionTLS12,
		ServerName:   cfg.serverName, // important for SNI + hostname verification
	}

	return tlsCfg, nil
}

func isNetClosed(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, net.ErrClosed) {
		return true
	}
	// Fallback for platform-specific text
	return strings.Contains(err.Error(), "use of closed network connection")
}

func handleConn(ctx context.Context, clientConn net.Conn, cfg config, tlsCfg *tls.Config) {
	defer clientConn.Close()
	clientAddr := clientConn.RemoteAddr().String()
	appLogger.Debug("incoming connection", "client", clientAddr)

	// Dial upstream with mTLS
	dialer := &net.Dialer{
		Timeout: cfg.dialTimeout,
	}

	rawUpstream, err := dialer.DialContext(ctx, "tcp", cfg.upstreamAddr)
	if err != nil {
		appLogger.Error("failed to connect to upstream",
			"upstream", cfg.upstreamAddr,
			"error", err)
		return
	}

	// Wrap in TLS client for mTLS
	tlsConn := tls.Client(rawUpstream, tlsCfg)
	if err := tlsConn.Handshake(); err != nil {
		appLogger.Error("TLS handshake failed",
			"upstream", cfg.upstreamAddr,
			"error", err)
		rawUpstream.Close()
		return
	}

	defer tlsConn.Close()

	appLogger.Info("proxied connection over mTLS",
		"client", clientAddr,
		"upstream", cfg.upstreamAddr)

	// Bi-directional copy: client <-> upstream
	errCh := make(chan error, 2)

	// Upstream -> client
	go func() {
		_, err := io.Copy(clientConn, tlsConn)
		errCh <- err
	}()

	// Client -> upstream
	go func() {
		_, err := io.Copy(tlsConn, clientConn)
		errCh <- err
	}()

	// Wait for either direction to finish
	err1 := <-errCh
	if err1 != nil && err1 != io.EOF {
		appLogger.Warn("proxy copy error (first direction)", "error", err1)
	}

	// Close both sides to stop the other copy
	_ = clientConn.Close()
	_ = tlsConn.Close()

	// Drain second error just so goroutine can exit cleanly
	err2 := <-errCh
	if err2 != nil && err2 != io.EOF && !isNetClosed(err2) {
		appLogger.Warn("proxy copy error (second direction)", "error", err2)
	}

	appLogger.Debug("connection closed", "client", clientAddr)
}
