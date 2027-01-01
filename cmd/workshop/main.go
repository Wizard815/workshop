// workshop starts throwaway job and workspace containers for apps and AI
// agents, on its own Docker or on Forgejo runners. Settings come
// from WORKSHOP_* variables; see docs/config.md.
package main

import (
	"context"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/wizard815/workshop/internal/docker"
	"github.com/wizard815/workshop/internal/forge"
	"github.com/wizard815/workshop/internal/gateway"
	"github.com/wizard815/workshop/internal/guard"
	"github.com/wizard815/workshop/internal/shop"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "relay" {
		// Inside a workspace: the port proxy's end (see internal/shop/ports.go).
		if err := shop.Relay(os.Args[2], os.Stdin, os.Stdout); err != nil {
			os.Stderr.WriteString(err.Error() + "\n")
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 4 && os.Args[1] == "guard" {
		// workshop guard <docker.sock> <listen.sock>: the filter in front of
		// Workshop's own Docker (internal/guard). Only it can reach the real
		// socket; the app talks to <listen.sock>.
		cfg, err := shop.ConfigFromEnv(os.Environ())
		if err != nil {
			log.Fatalf("workshop guard can't start:\n%v", err)
		}
		_ = os.Remove(os.Args[3])
		l, err := net.Listen("unix", os.Args[3])
		if err != nil {
			log.Fatal(err)
		}
		_ = os.Chmod(os.Args[3], 0o666) // its folder decides who may reach it
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		defer stop()
		log.Printf("workshop guard: %s -> %s", os.Args[3], os.Args[2])
		if err := guard.Serve(ctx, l, guard.New(os.Args[2], shop.GuardPolicy(cfg))); err != nil {
			log.Fatal(err)
		}
		return
	}
	cfg, err := shop.ConfigFromEnv(os.Environ())
	if err != nil {
		log.Fatalf("workshop can't start:\n%v", err)
	}
	var dk *docker.Client
	if cfg.DockerHost != "" {
		dk, err = docker.New(cfg.DockerHost)
		if err != nil {
			log.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		for i := 0; ; i++ {
			if err := dk.Ping(ctx); err == nil {
				break
			} else if ctx.Err() != nil {
				log.Printf("Docker at %s is not answering (%v); local runs fail until it does", cfg.DockerHost, err)
				break
			}
			time.Sleep(time.Second)
		}
		cancel()
	}
	if cfg.HubURL != "" {
		runNode(cfg, dk)
		return
	}
	var fj *forge.Client
	if cfg.ForgeURL != "" {
		fj = &forge.Client{URL: cfg.ForgeURL, Token: cfg.ForgeToken}
	}
	s, err := shop.New(cfg, dk, fj)
	if err != nil {
		log.Fatal(err)
	}
	rctx, rcancel := context.WithTimeout(context.Background(), time.Minute)
	s.Recover(rctx)
	rcancel()
	ctx, stop := context.WithCancel(context.Background())
	go s.Loop(ctx)
	go s.Previews(ctx)

	gw := gateway.New(gateway.Options{App: "workshop", Timeout: time.Duration(cfg.MaxMinutes)*time.Minute + cfg.QueueWait + 10*time.Minute},
		s.GatewayKeys(), &shop.GatewayBackend{S: s})
	web := &shop.Web{S: s, GW: gw}
	srv := &http.Server{Addr: cfg.Addr, Handler: web.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		log.Printf("Workshop on %s (dashboard %s, MCP %s/mcp, local Docker %v, Forgejo %v, %d callers)",
			cfg.Addr, cfg.PublicURL, cfg.PublicURL, dk != nil, cfg.ForgeURL != "", len(cfg.Callers))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	<-sig
	log.Print("stopping: jobs on Workshop's Docker end; workspaces and Forgejo jobs carry on")
	stop()
	gw.Shutdown()
	sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer scancel()
	_ = srv.Shutdown(sctx)
}

// runNode is node mode (workshop-node): no web server, nothing listens. It
// dials the hub, runs what it is handed on this PC's own Docker and sends
// the results back.
func runNode(cfg shop.Config, dk *docker.Client) {
	cfg.Callers, cfg.ForgeURL, cfg.ForgeToken, cfg.TestsRepo = nil, "", "", ""
	cfg.DefaultGPU, cfg.GPURetry = "", false // the hub decides GPUs and retries
	s, err := shop.New(cfg, dk, nil)
	if err != nil {
		log.Fatal(err)
	}
	rctx, rcancel := context.WithTimeout(context.Background(), time.Minute)
	s.Recover(rctx)
	rcancel()
	ctx, stop := context.WithCancel(context.Background())
	go s.Loop(ctx)
	log.Printf("Workshop node %s: dialing %s (%g CPUs, %d MB, Docker %v)", cfg.NodeName, cfg.HubURL, cfg.TotalCPUs, cfg.TotalMemoryMB, dk != nil)
	go (&shop.NodeAgent{S: s}).Run(ctx)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	<-sig
	log.Print("node stopping: jobs here end; workspaces carry on and report again next start")
	stop()
}
