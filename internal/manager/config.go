// SPDX-License-Identifier: Apache-2.0
package manager

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/cas"
	"github.com/BaiTian6641/RayFlock/internal/contracts"
	"github.com/BaiTian6641/RayFlock/internal/discovery"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

const (
	defaultListenAddr             = ":8443"
	defaultVersion                = "0.1.0"
	defaultMaintenanceInterval    = 30 * time.Second
	defaultWorkerHeartbeatTimeout = 90 * time.Second
	defaultSchedulerInterval      = 250 * time.Millisecond
	defaultSessionLeaseTTL        = 5 * time.Minute
	defaultSessionCoalesceWindow  = 16 * time.Millisecond
)

// Config configures the RayFlock Manager HTTP/TLS/WebSocket control plane server.
// Any nil subsystem dependency (Store, Auth, CAS, Scheduler, Sessions) is automatically
// constructed using DataDir when NewServer is called.
type Config struct {
	ListenAddr      string
	DataDir         string
	ManagerID       string
	Version         string
	InsecureHTTP    bool
	TLSCertPath     string
	TLSKeyPath      string
	EnableMDNS      bool
	CASMaxDiskBytes int64
	CASGracePeriod  time.Duration

	Store      contracts.Store
	Auth       contracts.Authenticator
	CAS        contracts.BlobStore
	Scheduler  contracts.Scheduler
	Sessions   contracts.SessionCoordinator
	Advertiser discovery.Advertiser
	Logger     *slog.Logger

	// Optional tuning hooks (zero values apply production defaults).
	Clock                  func() time.Time
	MaintenanceInterval    time.Duration
	WorkerHeartbeatTimeout time.Duration
	SchedulerInterval      time.Duration
	SessionLeaseTTL        time.Duration
	SessionCoalesceWindow  time.Duration
}

func (c *Config) normalize() error {
	if strings.TrimSpace(c.ListenAddr) == "" {
		c.ListenAddr = fmt.Sprintf(":%d", protocol.DefaultManagerPort)
	}
	if strings.TrimSpace(c.Version) == "" {
		c.Version = defaultVersion
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	if c.Clock == nil {
		c.Clock = func() time.Time { return time.Now().UTC() }
	}
	if c.CASGracePeriod == 0 {
		c.CASGracePeriod = cas.DefaultGracePeriod
	}
	if c.MaintenanceInterval <= 0 {
		c.MaintenanceInterval = defaultMaintenanceInterval
	}
	if c.WorkerHeartbeatTimeout <= 0 {
		c.WorkerHeartbeatTimeout = defaultWorkerHeartbeatTimeout
	}
	if c.SchedulerInterval <= 0 {
		c.SchedulerInterval = defaultSchedulerInterval
	}
	if c.SessionLeaseTTL <= 0 {
		c.SessionLeaseTTL = defaultSessionLeaseTTL
	}
	if c.SessionCoalesceWindow <= 0 {
		c.SessionCoalesceWindow = defaultSessionCoalesceWindow
	}

	needsDataDir := c.Store == nil || c.CAS == nil || (!c.InsecureHTTP && (c.TLSCertPath == "" || c.TLSKeyPath == ""))
	if strings.TrimSpace(c.DataDir) == "" {
		if needsDataDir {
			c.DataDir = filepath.Join(".", ".rayflock-manager")
		}
	}
	if c.DataDir != "" {
		absDir, err := filepath.Abs(c.DataDir)
		if err != nil {
			return fmt.Errorf("resolve data dir: %w", err)
		}
		c.DataDir = absDir
		if err := os.MkdirAll(c.DataDir, 0o700); err != nil {
			return fmt.Errorf("create data dir: %w", err)
		}
	}

	if strings.TrimSpace(c.ManagerID) == "" {
		id, err := loadOrCreateManagerID(c.DataDir)
		if err != nil {
			return err
		}
		c.ManagerID = id
	}
	return nil
}

func loadOrCreateManagerID(dataDir string) (string, error) {
	if dataDir != "" {
		idPath := filepath.Join(dataDir, "manager_id")
		if raw, err := os.ReadFile(idPath); err == nil {
			if id := strings.TrimSpace(string(raw)); id != "" {
				return id, nil
			}
		}
		id, err := generateManagerID()
		if err != nil {
			return "", err
		}
		_ = os.WriteFile(idPath, []byte(id+"\n"), 0o600)
		return id, nil
	}
	return generateManagerID()
}

func generateManagerID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate manager id: %w", err)
	}
	return "mgr_" + hex.EncodeToString(b[:]), nil
}
