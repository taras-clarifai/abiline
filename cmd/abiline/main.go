package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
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
	return server.RunSession(ctx, file, flags.Arg(0), os.Stdin, output)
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
	// The controller lock is held, so a socket left by a crash can be replaced safely.
	info, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err == nil && info.Mode()&os.ModeSocket != 0 {
		if err := os.Remove(path); err != nil {
			return nil, err
		}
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

func newHTTPServer(ctx context.Context, handler http.Handler, errorLog *log.Logger, writeTimeout time.Duration) *http.Server {
	return &http.Server{
		Handler:           handler,
		ErrorLog:          errorLog,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    16 << 10,
	}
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
	errorLog := slog.NewLogLogger(logger.Handler(), slog.LevelError)
	// Drain in-flight API requests on shutdown, but stop waiting for manual publications.
	api := newHTTPServer(context.WithoutCancel(ctx), controller.Handler(), errorLog, 20*time.Second)
	operator := newHTTPServer(ctx, publishHandler(controller), errorLog, server.ManualPublishTimeout+10*time.Second)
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
		start(api, l)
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
	if err := errors.Join(api.Shutdown(shutdown), operator.Shutdown(shutdown)); err != nil {
		return errors.Join(err, api.Close(), operator.Close())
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
