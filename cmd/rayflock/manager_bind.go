// SPDX-License-Identifier: Apache-2.0
package main

import (
	"context"
	"fmt"
	"time"

	"github.com/BaiTian6641/RayFlock/cmd/rayflock/version"
	"github.com/BaiTian6641/RayFlock/internal/auth"
	"github.com/BaiTian6641/RayFlock/internal/manager"
)

func init() {
	RunManagerFunc = runEmbeddedManager
}

func runEmbeddedManager(ctx context.Context, cfg ManagerRunConfig) error {
	srv, err := manager.NewServer(manager.Config{
		ListenAddr:      cfg.ListenAddr,
		DataDir:         cfg.DataDir,
		Version:         version.Version,
		InsecureHTTP:    cfg.InsecureHTTP,
		TLSCertPath:     cfg.TLSCertPath,
		TLSKeyPath:      cfg.TLSKeyPath,
		EnableMDNS:      cfg.EnableMDNS,
		CASMaxDiskBytes: cfg.CASMaxDiskBytes,
	})
	if err != nil {
		return fmt.Errorf("init manager server: %w", err)
	}
	if err := srv.Start(ctx); err != nil {
		return fmt.Errorf("start manager server: %w", err)
	}

	adminToken, err := srv.BootstrapAdminToken(ctx)
	if err != nil {
		_ = srv.Shutdown(context.Background())
		return fmt.Errorf("bootstrap admin token: %w", err)
	}

	var joinPIN string
	if authSvc := auth.NewService(srv.Store()); authSvc != nil {
		if pin, _, _, pinErr := authSvc.CreatePairingPIN(ctx, "cli-bootstrap", 30*time.Minute); pinErr == nil {
			joinPIN = pin
		}
	}

	if cfg.OnReady != nil {
		cfg.OnReady(srv.URL(), srv.TLSFingerprintSHA256(), adminToken, joinPIN)
	}

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}
