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
	"path/filepath"
	"runtime/debug"
	"sync"
	"syscall"
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/server"
)

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "session" || os.Args[1] == "publish") {
		if err := runLocal(context.Background(), os.Args[1], os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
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

func runLocal(ctx context.Context, command string, args []string, output io.Writer) error {
	flags := flag.NewFlagSet("abiline "+command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	path := flags.String("config", "/etc/abiline/abiline.yaml", "YAML configuration file")
	if err := flags.Parse(args); err != nil || flags.NArg() != 1 || !common.ValidateTaskID(flags.Arg(0)) {
		return fmt.Errorf("usage: abiline %s [-config path] task_<uuid>", command)
	}
	file, err := os.Open(*path)
	if err != nil {
		return err
	}
	defer file.Close()
	if command == "publish" {
		root, err := server.LocalStateDirectory(file)
		if err != nil {
			return err
		}
		return requestPublish(ctx, root, flags.Arg(0), output)
	}
	cmd, err := server.SessionCommand(ctx, file, flags.Arg(0))
	if err != nil {
		return err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, output, os.Stderr
	return cmd.Run()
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
	configs, err := server.LoadConfigs(input)
	if err != nil {
		if *configPath != "" {
			return fmt.Errorf("%s: %w", *configPath, err)
		}
		return err
	}
	cfg := configs[0]
	logger := common.NewLoggerAtLevel(output, slog.LevelDebug)
	logger.DebugContext(ctx, "server configuration loaded", "max_concurrent", cfg.MaxConcurrent, "max_queued", cfg.MaxQueued)
	open := db.Open
	var services []*server.Service
	for _, provider := range configs {
		store, err := open(ctx, provider.DatabasePath)
		if err != nil {
			return err
		}
		defer func() { returnErr = errors.Join(returnErr, store.Close()) }()
		if len(services) == 0 {
			open = store.OpenSibling
		}
		service, err := server.NewService(provider, store, logger)
		if err != nil {
			return err
		}
		services = append(services, service)
	}
	return serve(ctx, cfg, services, logger)
}

func listenUnix(ctx context.Context, cfg server.NetworkConfig) (net.Listener, error) {
	path := cfg.UnixSocket
	dir, err := os.Lstat(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	if !dir.IsDir() || dir.Mode().Perm()&0022 != 0 || dir.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return nil, errSocketDirectory
	}
	mode := os.FileMode(0660)
	if cfg.UnixSocketAllowOthers {
		if dir.Mode()&0001 == 0 {
			return nil, errSocketTraversal
		}
		// Linux requires write permission on the socket to connect.
		mode |= 0002
	}
	return listenSocket(ctx, path, mode)
}

func listenSocket(ctx context.Context, path string, mode os.FileMode) (net.Listener, error) {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, mode); err != nil {
		return nil, errors.Join(err, listener.Close())
	}
	return listener, nil
}

func serve(ctx context.Context, cfg *server.Config, services []*server.Service, logger *slog.Logger) error {
	controller := server.NewController(services...)
	for _, service := range services {
		if err := service.Recover(ctx); err != nil {
			return err
		}
	}
	state, err := os.Open(cfg.RootDirectory)
	if err != nil {
		return err
	}
	defer state.Close()
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.Address())
	if err != nil {
		return err
	}
	private, err := listenPublish(ctx, state)
	if err != nil {
		return errors.Join(err, listener.Close())
	}
	listeners := []net.Listener{listener}
	if cfg.Network.UnixSocket != "" {
		socket, err := listenUnix(ctx, cfg.Network)
		if err != nil {
			return errors.Join(err, private.Close(), listener.Close())
		}
		listeners = append(listeners, socket)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	httpServer := &http.Server{
		Handler:           controller.Handler(),
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
		BaseContext:       func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      20 * time.Second,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    16 << 10,
	}
	operator := &http.Server{
		Handler:           publishHandler(controller),
		ErrorLog:          httpServer.ErrorLog,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: httpServer.ReadHeaderTimeout,
		ReadTimeout:       httpServer.ReadTimeout,
		MaxHeaderBytes:    httpServer.MaxHeaderBytes,
	}
	var activities sync.WaitGroup
	for _, service := range services {
		activities.Go(func() { service.Maintain(ctx) })
	}
	activities.Go(func() { controller.RunWorkers(ctx) })
	exited := make(chan error, len(listeners)+1)
	start := func(srv *http.Server, l net.Listener) {
		activities.Go(func() {
			exited <- srv.Serve(l)
			cancel()
		})
	}
	start(operator, private)
	for _, l := range listeners {
		start(httpServer, l)
	}
	go func() {
		activities.Wait()
		close(exited)
	}()
	logger.InfoContext(ctx, "listening", "address", listener.Addr().String(), "unix_socket", cfg.Network.UnixSocket, "version", buildRevision())

	<-ctx.Done()
	logger.DebugContext(ctx, "stopping HTTP server and workers")
	shutdown, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	if err := errors.Join(httpServer.Shutdown(shutdown), operator.Shutdown(shutdown)); err != nil {
		return errors.Join(err, httpServer.Close(), operator.Close())
	}
	var serveErr error
	for {
		select {
		case err, ok := <-exited:
			if !ok {
				return serveErr
			}
			if !errors.Is(err, http.ErrServerClosed) {
				serveErr = errors.Join(serveErr, err)
			}
		case <-shutdown.Done():
			return errors.Join(serveErr, shutdown.Err())
		}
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
var errSocketDirectory = errors.New("Unix socket directory must be owned by the service account and not writable by group or others")
var errSocketTraversal = errors.New("network.unix_socket_allow_others requires directory traversal for others (set RuntimeDirectoryMode=0751)")
