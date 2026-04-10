//go:build windows

package main

import (
	"context"
	"errors"
	"os"

	"golang.org/x/sys/windows/svc"
)

func runPlatform(cfg config) error {
	isService, err := svc.IsWindowsService()
	if err != nil {
		return err
	}

	if !isService {
		return runWindowsConsole(cfg)
	}

	return svc.Run(cfg.serviceName, &windowsService{cfg: cfg})
}

func runWindowsConsole(cfg config) error {
	a, err := newApp(cfg)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// For console mode on Windows, keep a simple Ctrl+C handler.
	// os.Interrupt works for console apps.
	interruptCh := make(chan os.Signal, 1)
	// signal package is intentionally omitted from service path;
	// only used in console mode.
	// Add:
	// signal.Notify(interruptCh, os.Interrupt)
	// defer signal.Stop(interruptCh)

	go func() {
		<-interruptCh
		appLogger.Info("console interrupt received")
		cancel()
	}()

	return a.run(ctx)
}

type windowsService struct {
	cfg config
}

func (m *windowsService) Execute(args []string, req <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	const cmdsAccepted = svc.AcceptStop | svc.AcceptShutdown

	status <- svc.Status{State: svc.StartPending}

	a, err := newApp(m.cfg)
	if err != nil {
		appLogger.Error("failed to initialize app", "error", err)
		return true, 1
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- a.run(ctx)
	}()

	status <- svc.Status{State: svc.Running, Accepts: cmdsAccepted}

	for {
		select {
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				status <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				appLogger.Info("service stop requested")
				status <- svc.Status{State: svc.StopPending}
				cancel()

				err := <-runErrCh
				if err != nil && !errors.Is(err, context.Canceled) {
					appLogger.Error("service stopped with error", "error", err)
					return false, 1
				}
				return false, 0
			default:
			}

		case err := <-runErrCh:
			if err != nil && !errors.Is(err, context.Canceled) {
				appLogger.Error("service runtime error", "error", err)
				return false, 1
			}
			return false, 0
		}
	}
}
