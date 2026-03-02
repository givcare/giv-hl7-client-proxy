package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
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

	caFile              string
	clientCert          string
	clientKey           string
	clientKeyPassPhrase string
	serverName          string
	dialTimeout         time.Duration
	idleTimeout         time.Duration
}

// cliOptions captures user-facing CLI arguments.
// File path values are represented as strings in Go.
type cliOptions struct {
	In                  string
	Out                 string
	ClientCert          string
	ClientKey           string
	ClientKeyPassPhrase string
	RootCACert          string
	ServerName          string
	DialTimeoutSeconds  int
	IdleTimeoutSeconds  int
}

func main() {
	cfg := parseFlags()

	if cfg.serverName == "" {
		// default SNI/ServerName is host part of upstream
		host, _, err := net.SplitHostPort(cfg.upstreamAddr)
		if err == nil {
			cfg.serverName = host
		}
	}

	tlsCfg, err := loadTLSConfig(cfg)
	if err != nil {
		log.Fatalf("failed to load TLS config: %v", err)
	}

	ln, err := net.Listen("tcp", cfg.listenAddr)
	if err != nil {
		log.Fatalf("failed to listen on %s: %v", cfg.listenAddr, err)
	}
	defer ln.Close()

	log.Printf("MLLP proxy listening on %s -> mTLS to %s (serverName=%q)",
		cfg.listenAddr, cfg.upstreamAddr, cfg.serverName)

	// Graceful shutdown handling
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		s := <-sigCh
		log.Printf("shutdown signal received: %v", s)
		cancel()
		_ = ln.Close() // this will unblock Accept
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				log.Println("listener closed, shutting down")
				return
			default:
				log.Printf("accept error: %v", err)
				continue
			}
		}

		go handleConn(ctx, conn, cfg, tlsCfg)
	}
}

func parseFlags() config {
	opts := cliOptions{
		In:                  "127.0.0.1:6660",
		Out:                 "127.0.0.1:6661",
		ClientCert:          "./client.crt",
		ClientKey:           "./client.key",
		RootCACert:          "./ca.pem",
		ClientKeyPassPhrase: "",
		ServerName:          "",
		DialTimeoutSeconds:  10,
		IdleTimeoutSeconds:  30,
	}

	// Getopt-style long options.
	flag.StringVar(&opts.In, "in", opts.In,
		"local listen address for plain MLLP (e.g. 127.0.0.1:6660)")
	flag.StringVar(&opts.Out, "out", opts.Out,
		"upstream MLLP server address using mTLS (host:port)")
	flag.StringVar(&opts.ClientCert, "client-cert", opts.ClientCert,
		"client certificate filepath for mTLS")
	flag.StringVar(&opts.ClientKey, "client-key", opts.ClientKey,
		"client private key filepath for mTLS")
	flag.StringVar(&opts.ClientKeyPassPhrase, "client-key-passphrase", opts.ClientKeyPassPhrase,
		"optional passphrase for client private key")
	flag.StringVar(&opts.RootCACert, "root-ca-cert", opts.RootCACert,
		"root CA certificate filepath used to verify upstream server")
	flag.StringVar(&opts.ServerName, "servername", "",
		"TLS ServerName/SNI for upstream (defaults to upstream host)")
	flag.IntVar(&opts.DialTimeoutSeconds, "dial-timeout", opts.DialTimeoutSeconds,
		"upstream dial timeout in seconds")
	flag.IntVar(&opts.IdleTimeoutSeconds, "idle-timeout", opts.IdleTimeoutSeconds,
		"idle read/write timeout in seconds for active proxy connections")

	// Getopt-style short aliases.
	flag.StringVar(&opts.In, "i", opts.In, "alias for -in")
	flag.StringVar(&opts.Out, "o", opts.Out, "alias for -out")
	flag.StringVar(&opts.ClientCert, "c", opts.ClientCert, "alias for -client-cert")
	flag.StringVar(&opts.ClientKey, "k", opts.ClientKey, "alias for -client-key")
	flag.StringVar(&opts.ClientKeyPassPhrase, "p", opts.ClientKeyPassPhrase, "alias for -client-key-passphrase")
	flag.StringVar(&opts.RootCACert, "r", opts.RootCACert, "alias for -root-ca-cert")

	flag.Parse()

	if opts.In == "" || opts.Out == "" {
		log.Fatal("both -in and -out must be specified")
	}

	return config{
		listenAddr:          opts.In,
		upstreamAddr:        opts.Out,
		caFile:              opts.RootCACert,
		clientCert:          opts.ClientCert,
		clientKey:           opts.ClientKey,
		clientKeyPassPhrase: opts.ClientKeyPassPhrase,
		serverName:          opts.ServerName,
		dialTimeout:         time.Duration(opts.DialTimeoutSeconds) * time.Second,
		idleTimeout:         time.Duration(opts.IdleTimeoutSeconds) * time.Second,
	}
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
	log.Printf("incoming connection from %s", clientAddr)

	// Dial upstream with mTLS
	dialer := &net.Dialer{
		Timeout: cfg.dialTimeout,
	}

	rawUpstream, err := dialer.DialContext(ctx, "tcp", cfg.upstreamAddr)
	if err != nil {
		log.Printf("failed to connect to upstream %s: %v",
			cfg.upstreamAddr, err)
		return
	}

	// Wrap in TLS client for mTLS
	tlsConn := tls.Client(rawUpstream, tlsCfg)
	_ = tlsConn.SetDeadline(time.Now().Add(cfg.dialTimeout))
	if err := tlsConn.Handshake(); err != nil {
		log.Printf("TLS handshake failed to %s: %v",
			cfg.upstreamAddr, err)
		rawUpstream.Close()
		return
	}
	_ = tlsConn.SetDeadline(time.Time{})

	defer tlsConn.Close()

	log.Printf("proxied %s <-> %s over mTLS", clientAddr, cfg.upstreamAddr)

	// Bi-directional copy: client <-> upstream
	errCh := make(chan error, 2)

	// Upstream -> client
	go func() {
		errCh <- copyWithIdleTimeout(clientConn, tlsConn, cfg.idleTimeout)
	}()

	// Client -> upstream
	go func() {
		errCh <- copyWithIdleTimeout(tlsConn, clientConn, cfg.idleTimeout)
	}()

	// Wait for either direction to finish
	err1 := <-errCh
	if err1 != nil && err1 != io.EOF {
		log.Printf("proxy copy error (first): %v", err1)
	}

	// Close both sides to stop the other copy
	_ = clientConn.Close()
	_ = tlsConn.Close()

	// Drain second error just so goroutine can exit cleanly
	err2 := <-errCh
	if err2 != nil && err2 != io.EOF && !isNetClosed(err2) {
		log.Printf("proxy copy error (second): %v", err2)
	}

	log.Printf("connection closed for %s", clientAddr)
}

func copyWithIdleTimeout(dst net.Conn, src net.Conn, idleTimeout time.Duration) error {
	buf := make([]byte, 32*1024)
	for {
		_ = src.SetReadDeadline(time.Now().Add(idleTimeout))
		n, readErr := src.Read(buf)
		if n > 0 {
			_ = dst.SetWriteDeadline(time.Now().Add(idleTimeout))
			if _, writeErr := dst.Write(buf[:n]); writeErr != nil {
				return writeErr
			}
		}
		if readErr != nil {
			return readErr
		}
	}
}
