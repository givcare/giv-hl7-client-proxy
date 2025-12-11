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

	caFile      string
	clientCert  string
	clientKey   string
	serverName  string
	dialTimeout time.Duration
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
	var cfg config

	flag.StringVar(&cfg.listenAddr, "listen", "127.0.0.1:6660",
		"local listen address for plain MLLP (e.g. 127.0.0.1:6660)")
	flag.StringVar(&cfg.upstreamAddr, "upstream", "127.0.0.1:6661",
		"upstream MLLP server address using mTLS (host:port)")

	flag.StringVar(&cfg.caFile, "ca", "./ca.pem",
		"CA certificate file used to verify upstream server")
	flag.StringVar(&cfg.clientCert, "cert", "./client.crt",
		"client certificate for mTLS")
	flag.StringVar(&cfg.clientKey, "key", "./client.key",
		"client private key for mTLS")
	flag.StringVar(&cfg.serverName, "servername", "",
		"TLS ServerName/SNI for upstream (defaults to upstream host)")

	var dialTimeoutSec int
	flag.IntVar(&dialTimeoutSec, "dial-timeout", 10,
		"upstream dial timeout in seconds")

	flag.Parse()

	cfg.dialTimeout = time.Duration(dialTimeoutSec) * time.Second

	if cfg.listenAddr == "" || cfg.upstreamAddr == "" {
		log.Fatal("both -listen and -upstream must be specified")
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
	if err := tlsConn.Handshake(); err != nil {
		log.Printf("TLS handshake failed to %s: %v",
			cfg.upstreamAddr, err)
		rawUpstream.Close()
		return
	}

	defer tlsConn.Close()

	log.Printf("proxied %s <-> %s over mTLS", clientAddr, cfg.upstreamAddr)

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
