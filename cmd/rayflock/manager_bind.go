// SPDX-License-Identifier: Apache-2.0
package main

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BaiTian6641/RayFlock/cmd/rayflock/version"
	"github.com/BaiTian6641/RayFlock/internal/auth"
	"github.com/BaiTian6641/RayFlock/internal/manager"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

func init() {
	RunManagerFunc = runEmbeddedManager
}

type internalCredentials struct {
	AdminPublicKeys []ed25519.PublicKey `json:"-"`
	WorkerToken     string              `json:"worker_token"`
	CompanionToken  string              `json:"companion_token"`
}

func loadInternalCredentials(ctx context.Context, srv *manager.Server, dir, workerID string) (internalCredentials, error) {
	path := filepath.Join(dir, "internal_creds.json")
	var creds internalCredentials
	raw, err := readPrivateFile(path)
	if err == nil {
		if err := json.Unmarshal(raw, &creds); err != nil {
			return creds, fmt.Errorf("decode %s: %w", path, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return creds, err
	}
	service := auth.NewService(srv.Store())
	// Reuse only tokens bound to this identity in this Manager's database.
	ensure := func(token *string, role protocol.Role, subject string, scopes []string) error {
		if *token != "" {
			p, err := service.VerifyBearer(ctx, *token, scopes[0])
			if err != nil {
				return fmt.Errorf("verify stored internal %s token: %w", role, err)
			}
			if p.Role != role {
				return fmt.Errorf("unexpected internal %s token role", role)
			}
			if p.SubjectID == subject {
				return nil
			}
		}
		newToken, _, err := service.MintToken(ctx, role, subject, scopes, 0, false)
		*token = newToken
		return err
	}
	if err := ensure(&creds.WorkerToken, protocol.RoleWorker, workerID, []string{"worker:connect", "tasks:execute", "sessions:execute", "cas:read", "cas:write"}); err != nil {
		return creds, err
	}
	if err := ensure(&creds.CompanionToken, protocol.RoleClient, "local-companion", []string{"nodes:read", "jobs:*", "sessions:*", "cas:*"}); err != nil {
		return creds, err
	}
	creds.AdminPublicKeys = srv.WorkerSigningKeys(ctx)
	return creds, writePrivateJSON(path, creds)
}

func runEmbeddedManager(ctx context.Context, cfg ManagerRunConfig) (runErr error) {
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
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		runErr = errors.Join(runErr, srv.Shutdown(shutdownCtx))
	}()
	if err := srv.Start(ctx); err != nil {
		return fmt.Errorf("start manager server: %w", err)
	}
	var creds internalCredentials
	if cfg.InternalWorkerID != "" {
		creds, err = loadInternalCredentials(ctx, srv, cfg.DataDir, cfg.InternalWorkerID)
		if err != nil {
			return fmt.Errorf("prepare internal credentials: %w", err)
		}
	}
	joinPIN, err := srv.CreateStartupPairingPIN(ctx, "cli-bootstrap", 30*time.Minute)
	if err != nil {
		return fmt.Errorf("create external pairing PIN: %w", err)
	}
	adminToken, err := srv.BootstrapAdminToken(ctx)
	if err != nil {
		return fmt.Errorf("bootstrap admin token: %w", err)
	}
	if cfg.OnReady != nil {
		baseURL := srv.URL()
		if host, port, err := net.SplitHostPort(srv.Addr()); err == nil && net.ParseIP(host).IsUnspecified() {
			baseURL = strings.TrimSuffix(baseURL, srv.Addr()) + net.JoinHostPort("127.0.0.1", port)
		}
		if err := cfg.OnReady(baseURL, srv.TLSFingerprintSHA256(), adminToken, joinPIN, creds); err != nil {
			return err
		}
	}
	<-ctx.Done()
	return nil
}
