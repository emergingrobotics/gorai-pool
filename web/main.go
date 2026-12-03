// Command pool-web is the pool control web site (web/VISION.md): Cognito login,
// the pool's state, and the robot's settings, on the host that runs the robot.
//
//	pool-web                      serve (settings from the environment; see config.go)
//	pool-web render <release robot.json> [reason]
//	                              build the host's robot.json from a release's and
//	                              the settings people changed (what a deploy runs)
//	pool-web versions             list the kept robot.json versions
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if len(os.Args) > 1 {
		if err := tool(os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "pool-web:", err)
			os.Exit(1)
		}
		return
	}
	if err := serve(log); err != nil {
		log.Error("pool-web", "error", err)
		os.Exit(1)
	}
}

func toolStore() *Store {
	dir := env("POOL_WEB_ROBOT_DIR", "/opt/gorai-pool/conf")
	bin := env("POOL_WEB_ROBOT_BIN", "/opt/gorai-pool/gorai-pool")
	if bin == "none" {
		bin = ""
	}
	return newStore(dir, bin)
}

func tool(args []string) error {
	switch args[0] {
	case "render":
		if len(args) < 2 || len(args) > 3 {
			return errors.New("usage: pool-web render <release robot.json> [reason]")
		}
		b, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		reason := "deploy"
		if len(args) == 3 {
			reason = args[2]
		}
		version, dropped, err := toolStore().Render(context.Background(), b, "deploy", reason)
		for _, d := range dropped {
			fmt.Printf("dropped web setting %s: the release has no such component/service\n", d)
		}
		if err != nil {
			return err
		}
		if version == "" {
			fmt.Println("robot.json unchanged")
		} else {
			fmt.Printf("robot.json updated; the previous one is versions/%s\n", version)
		}
		return nil
	case "versions":
		vs, err := toolStore().Versions(0)
		if err != nil {
			return err
		}
		for _, v := range vs {
			fmt.Printf("%s  %s  %s  (%s)\n", v.Version, v.ReplacedAt, v.By, v.Reason)
			for _, c := range v.Changes {
				fmt.Printf("    %s: %s (now %s)\n", c.Label, c.To, c.From)
			}
		}
		return nil
	case "-h", "--help", "help":
		fmt.Println("usage: pool-web | pool-web render <release robot.json> [reason] | pool-web versions")
		return nil
	}
	return fmt.Errorf("unknown command %q (pool-web help)", args[0])
}

func serve(log *slog.Logger) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var auth *Auth
	for {
		// Cognito may be unreachable at boot: keep trying.
		if auth, err = newAuth(ctx, cfg); err == nil {
			break
		}
		log.Warn("login setup failed; retrying", "error", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(15 * time.Second):
		}
	}
	robot, err := newRobot(cfg.NATSURL, cfg.VMURL, cfg.VMAlertURL)
	if err != nil {
		return err
	}
	defer robot.Close()
	srv, err := newServer(cfg, auth, newStore(cfg.RobotDir, cfg.RobotBin), robot, log)
	if err != nil {
		return err
	}
	hs := &http.Server{Addr: cfg.Listen, Handler: srv.routes(), ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: 30 * time.Second, WriteTimeout: 3 * time.Minute, IdleTimeout: 2 * time.Minute}
	errc := make(chan error, 1)
	go func() { errc <- hs.ListenAndServe() }()
	log.Info("pool-web listening", "addr", cfg.Listen, "base_url", cfg.BaseURL, "robot_dir", cfg.RobotDir, "dev_user", cfg.DevUser != "")
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return hs.Shutdown(sctx)
}
