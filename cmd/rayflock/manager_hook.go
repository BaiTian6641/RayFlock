// SPDX-License-Identifier: Apache-2.0
package main

import "context"

// ManagerRunConfig defines the decoupled startup parameters passed to the
// RayFlock Manager server hook (bound at Gate 2 to internal/manager.NewServer).
type ManagerRunConfig struct {
	ListenAddr       string
	DataDir          string
	InsecureHTTP     bool
	TLSCertPath      string
	TLSKeyPath       string
	EnableMDNS       bool
	CASMaxDiskBytes  int64
	InternalWorkerID string
	OnReady          func(baseURL, tlsFP, adminToken, joinPIN string, creds internalCredentials) error
}

// RunManagerFunc is the standalone compilation hook bound to internal/manager
// at Gate 2 via manager_bind.go.
var RunManagerFunc func(ctx context.Context, cfg ManagerRunConfig) error
