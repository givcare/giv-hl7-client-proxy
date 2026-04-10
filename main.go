package main

import (
	"fmt"
	"os"
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	cfg := parseFlags()

	closeLog, err := configureLogging(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to configure logging: %v\n", err)
		os.Exit(1)
	}
	defer closeLog()

	if cfg.showVersion {
		fmt.Printf("version=%s commit=%s date=%s\n", version, commit, date)
		return
	}

	if err := runPlatform(cfg); err != nil {
		appLogger.Error("application stopped with error", "error", err)
		os.Exit(1)
	}
}
