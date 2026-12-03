// Command proxy runs the Go port of the Cloudflare Worker proxy.
// By default it starts the HTTP server and shows the live slot TUI.
// --notui starts only the server (headless mode for services).
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"proxy-llms-go/internal/config"
	"proxy-llms-go/internal/controllers"
	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/tui"
)

// setFlags collects repeated --set KEY=VALUE options.
type setFlags map[string]string

func (s setFlags) String() string { return fmt.Sprint(map[string]string(s)) }

func (s setFlags) Set(value string) error {
	key, val, ok := strings.Cut(value, "=")
	if !ok || key == "" {
		return fmt.Errorf("--set expects KEY=VALUE, got %q", value)
	}
	s[key] = val
	return nil
}

type cliOptions struct {
	configPath string
	overrides  setFlags
	noTUI      bool
	command    string
	rest       []string
}

func parseArgs(args []string) (cliOptions, error) {
	opts := cliOptions{overrides: setFlags{}}
	fs := flag.NewFlagSet("proxy", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.configPath, "config", "", "ruta al archivo KEY=VALUE de configuración")
	fs.Var(opts.overrides, "set", "sobrescribe una clave (repetible): --set PORT=8787")
	fs.BoolVar(&opts.noTUI, "notui", false, "arranca solo el servidor, sin el TUI")
	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	if fs.NArg() > 0 {
		opts.command = fs.Arg(0)
		opts.rest = fs.Args()[1:]
	}
	return opts, nil
}

func tuiOptions(port string, opts cliOptions) tui.Options {
	base := os.Getenv("PROXY_URL")
	if base == "" {
		base = "http://127.0.0.1:" + port
	}
	provider := os.Getenv("PROXY_PROVIDER")
	if provider == "" && len(opts.rest) > 0 {
		provider = opts.rest[0]
	}
	if provider == "" {
		provider = "nvidia"
	}
	interval := 2 * time.Second
	if raw := os.Getenv("TUI_REFRESH_MS"); raw != "" {
		if parsed, err := time.ParseDuration(raw + "ms"); err == nil && parsed > 0 {
			interval = parsed
		}
	}
	return tui.Options{BaseURL: base, Provider: provider, Interval: interval}
}

func main() {
	opts, err := parseArgs(os.Args[1:])
	if err != nil {
		log.Fatalf("invalid arguments: %v", err)
	}

	if opts.command == "embedded" {
		keys := config.EmbeddedKeys()
		if len(keys) == 0 {
			fmt.Println("sin variables embebidas (usa scripts/build.sh con ENV_FILE)")
			return
		}
		fmt.Println("variables embebidas:")
		for _, key := range keys {
			fmt.Println("  " + key)
		}
		return
	}

	cfg := config.LoadConfig(config.Options{
		ConfigPath: opts.configPath,
		Overrides:  opts.overrides,
	})

	port := cfg.Port
	if port == "" {
		port = "8787"
	}

	// "tui" monitors an already-running proxy without starting a new server.
	if opts.command == "tui" {
		if err := tui.Run(context.Background(), tuiOptions(port, opts)); err != nil {
			log.Fatalf("tui: %v", err)
		}
		return
	}

	logger.Configure(cfg.Debug, cfg.LogPayload, cfg.LogMetrics)
	// Durable rotating log on disk, independent of the TUI/stderr sink: if the
	// process crashes, the clues survive in <LOG_DIR>/proxy-llms.log.
	logger.SetFileLogging(cfg.LogDir, cfg.LogMaxBytes, cfg.LogMaxBackups)
	logger.Notice("file log -> %s (max %d bytes, %d backups)", cfg.LogDir, cfg.LogMaxBytes, cfg.LogMaxBackups)
	// Capture fd 2 into the log file: runtime fatal errors and unrecovered
	// panics in any goroutine are written by the Go runtime to fd 2, so this
	// is what guarantees the crash stack lands in <LOG_DIR>/proxy-llms.log.
	if err := logger.CaptureStderr(); err != nil {
		logger.Warn("could not capture stderr into the log file: %v", err)
	} else {
		logger.Notice("stderr captured into %s (crash stacks land on disk)", cfg.LogDir)
	}
	app, err := controllers.NewPersistent(cfg)
	if err != nil {
		log.Fatalf("persistent database: %v", err)
	}
	defer app.Close()
	server := &http.Server{
		Addr:              ":" + port,
		Handler:           app.Handler(),
		ReadHeaderTimeout: 30 * time.Second,
	}

	if opts.noTUI {
		logger.Notice("Go proxy listening on %s (sin TUI)", server.Addr)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server error: %v", err)
		}
		return
	}

	// Default: server in the background, live TUI in the foreground.
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	logger.Notice("Go proxy listening on %s (TUI activa)", server.Addr)

	if err := tui.Run(context.Background(), tuiOptions(port, opts)); err != nil {
		// No TTY (systemd, Docker, redirecciones): el proxy sigue sirviendo.
		logger.Warn("TUI no disponible (%v); continuando en modo headless", err)
		sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		select {
		case serveErr := <-errCh:
			if serveErr != nil && serveErr != http.ErrServerClosed {
				log.Fatalf("server error: %v", serveErr)
			}
		case <-sigCtx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = server.Shutdown(shutdownCtx)
		}
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = server.Shutdown(ctx)
	select {
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			log.Printf("server error: %v", err)
		}
	default:
	}
}
