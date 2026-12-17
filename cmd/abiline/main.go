package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"sync"
	"syscall"
	"time"

	"github.com/google/go-github/v93/github"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/server"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		if ctx.Err() != nil && errors.Is(err, context.Canceled) {
			return
		}
		common.NewLogger(os.Stdout).ErrorContext(ctx, "controller stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, output io.Writer) (returnErr error) {
	flags := flag.NewFlagSet("abiline", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configPath := flags.String("config", "", "YAML configuration file")
	showVersion := flags.Bool("version", false, "print the build's Git commit and exit")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errUnexpectedArgs
	}
	if *showVersion {
		_, err := io.WriteString(output, buildRevision()+"\n")
		return err
	}

	var input io.Reader
	if *configPath != "" {
		file, err := os.Open(*configPath)
		if err != nil {
			return err
		}
		defer file.Close()
		input = file
	}
	cfg, err := server.LoadConfig(input)
	if err != nil {
		if *configPath != "" {
			return fmt.Errorf("%s: %w", *configPath, err)
		}
		return err
	}
	logger := common.NewLoggerAtLevel(output, slog.LevelDebug)
	logger.DebugContext(ctx, "server configuration loaded", "max_concurrent", cfg.MaxConcurrent)
	store, err := db.Open(ctx, cfg.DatabasePath)
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, store.Close()) }()
	logger.DebugContext(ctx, "task database opened")
	client, err := github.NewClient(github.WithTimeout(requestTimeout), github.WithAuthToken(cfg.GitHubPAT))
	if err != nil {
		return err
	}
	service, err := server.NewService(cfg, store, client, logger)
	if err != nil {
		return err
	}
	return serve(ctx, cfg.Address(), service, logger)
}

func serve(ctx context.Context, address string, service *server.Service, logger *slog.Logger) error {
	if err := service.Recover(ctx); err != nil {
		return err
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", address)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	httpServer := &http.Server{
		Handler:           service.Handler(),
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      20 * time.Second,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    16 << 10,
	}
	var activities sync.WaitGroup
	activities.Go(func() { service.Maintain(ctx) })
	activities.Go(func() { service.RunWorkers(ctx) })
	exited := make(chan error, 1)
	go func() {
		err := httpServer.Serve(listener)
		cancel()
		activities.Wait()
		exited <- err
	}()
	logger.InfoContext(ctx, "listening", "address", listener.Addr().String(), "version", buildRevision())

	<-ctx.Done()
	logger.DebugContext(ctx, "stopping HTTP server and workers")
	shutdown, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	if err := httpServer.Shutdown(shutdown); err != nil {
		return errors.Join(err, httpServer.Close())
	}
	select {
	case err := <-exited:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-shutdown.Done():
		return shutdown.Err()
	}
}

func buildRevision() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" {
				return setting.Value
			}
		}
	}
	return "unknown"
}

var errUnexpectedArgs = errors.New("unexpected positional arguments")

const requestTimeout = 15 * time.Second
