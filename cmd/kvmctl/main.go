// Command kvmctl serves a REST API for managing KVM virtual machines through libvirt.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Satyam1023/kvmctl/internal/api"
	"github.com/Satyam1023/kvmctl/internal/kvm"
	"github.com/Satyam1023/kvmctl/internal/vm"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "kvmctl:", err)
		os.Exit(1)
	}
}

func run() error {
	listen := flag.String("listen", env("KVMCTL_LISTEN", "127.0.0.1:8080"), "address to serve the API on")
	socket := flag.String("libvirt-socket", env("KVMCTL_LIBVIRT_SOCKET", "/var/run/libvirt/libvirt-sock"), "libvirtd unix socket")
	pool := flag.String("pool", env("KVMCTL_POOL", "default"), "libvirt storage pool for VM disks")
	network := flag.String("network", env("KVMCTL_NETWORK", "default"), "libvirt network for VM NICs")
	insecure := flag.Bool("insecure", false, "allow serving on a non-loopback address without a token")
	flag.Parse()
	token := os.Getenv("KVMCTL_TOKEN")

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	if token == "" && !*insecure && !isLoopback(*listen) {
		return fmt.Errorf("refusing to serve on %s without KVMCTL_TOKEN (pass -insecure to override)", *listen)
	}

	lv, err := kvm.Dial(*socket)
	if err != nil {
		return err
	}
	defer lv.Disconnect()

	svc := vm.NewService(kvm.New(lv, kvm.Config{Pool: *pool, Network: *network, Logger: log}))
	srv := &http.Server{
		Addr:              *listen,
		Handler:           api.New(svc, api.Options{Token: token, Logger: log}),
		ReadHeaderTimeout: 10 * time.Second,
		// Creating a VM with a cloud-init seed can take a few seconds; keep this generous.
		WriteTimeout: 2 * time.Minute,
		IdleTimeout:  2 * time.Minute,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errc := make(chan error, 1)
	go func() {
		log.Info("serving", "addr", *listen, "pool", *pool, "network", *network, "auth", token != "")
		errc <- srv.ListenAndServe()
	}()

	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		log.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return err
		}
	case <-lv.Disconnected():
		return errors.New("lost connection to libvirt")
	}
	return nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
