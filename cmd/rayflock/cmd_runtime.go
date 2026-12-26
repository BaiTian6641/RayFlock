// SPDX-License-Identifier: Apache-2.0
package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/BaiTian6641/RayFlock/internal/auth"
	"github.com/BaiTian6641/RayFlock/internal/companion"
	"github.com/BaiTian6641/RayFlock/internal/contracts"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/tray"
	"github.com/BaiTian6641/RayFlock/internal/worker"
)

func newManagerCmd() *cobra.Command {
	var listenAddr string
	var dataDir string
	var insecureHTTP bool
	var tlsCert string
	var tlsKey string
	var enableMDNS bool
	var casMaxGB int64

	cmd := &cobra.Command{
		Use:   "manager",
		Short: "Start the RayFlock Manager control plane (REST/WS API, SQLite WAL, CAS, Web Monitor)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if RunManagerFunc == nil {
				return errors.New("manager runtime hook (RunManagerFunc) is not bound in this build")
			}
			ctx, stop := signalContext(cmd.Context())
			defer stop()

			out := cmd.OutOrStdout()
			cfg := ManagerRunConfig{
				ListenAddr:      listenAddr,
				DataDir:         dataDir,
				InsecureHTTP:    insecureHTTP,
				TLSCertPath:     tlsCert,
				TLSKeyPath:      tlsKey,
				EnableMDNS:      enableMDNS,
				CASMaxDiskBytes: casMaxGB * 1024 * 1024 * 1024,
				OnReady: func(baseURL, tlsFP, adminToken, joinPIN string) {
					printManagerReadyBanner(out, baseURL, tlsFP, adminToken, joinPIN)
				},
			}
			return RunManagerFunc(ctx, cfg)
		},
	}

	cmd.Flags().StringVar(&listenAddr, "listen", fmt.Sprintf(":%d", protocol.DefaultManagerPort), "Manager listen address (host:port)")
	cmd.Flags().StringVar(&dataDir, "data-dir", defaultRayFlockDataDir(), "Manager state & CAS storage directory")
	cmd.Flags().BoolVar(&insecureHTTP, "insecure-http", false, "Serve plain HTTP instead of TLS (dev/local labs only)")
	cmd.Flags().StringVar(&tlsCert, "tls-cert", "", "Path to TLS certificate PEM (auto-generates self-signed if empty)")
	cmd.Flags().StringVar(&tlsKey, "tls-key", "", "Path to TLS private key PEM")
	cmd.Flags().BoolVar(&enableMDNS, "mdns", true, "Advertise _rayflock._tcp.local. via mDNS")
	cmd.Flags().Int64Var(&casMaxGB, "cas-max-gb", 50, "Maximum CAS disk quota in GiB before pin-safe LRU GC")
	return cmd
}

func newUpCmd() *cobra.Command {
	var listenAddr string
	var dataDir string
	var insecureHTTP bool
	var tlsCert string
	var tlsKey string
	var enableMDNS bool
	var casMaxGB int64

	var workerID string
	var blenderBin string
	var scriptsDir string
	var cacheDir string
	var mockMode bool
	var mockProfile string
	var idleOnly bool
	var vramReserveMB int64
	var cpuThreads int
	var allowAutoexec bool
	var policyFile string

	var companionListen string
	var companionUDS string
	var companionTokenFile string
	var companionDiscoveryFile string
	var trayListen string
	var noWorker bool
	var noCompanion bool
	var noTray bool

	cmd := &cobra.Command{
		Use:   "up",
		Short: "Dual-role all-in-one startup: Manager + local Worker + Local Companion + Worker Tray",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if RunManagerFunc == nil {
				return errors.New("manager runtime hook (RunManagerFunc) is not bound in this build")
			}
			ctx, stop := signalContext(cmd.Context())
			defer stop()

			out := cmd.OutOrStdout()
			errOut := cmd.ErrOrStderr()

			subCtx, subCancel := context.WithCancel(ctx)
			defer subCancel()

			var subWG sync.WaitGroup
			var compSrv *companion.CompanionServer
			var traySrv *tray.TrayServer
			var cleanupMu sync.Mutex

			cleanup := func() {
				subCancel()
				cleanupMu.Lock()
				cs := compSrv
				ts := traySrv
				compSrv = nil
				traySrv = nil
				cleanupMu.Unlock()
				if cs != nil {
					_ = cs.Close()
				}
				if ts != nil {
					_ = ts.Close()
				}
				subWG.Wait()
			}
			defer cleanup()

			cfg := ManagerRunConfig{
				ListenAddr:      listenAddr,
				DataDir:         dataDir,
				InsecureHTTP:    insecureHTTP,
				TLSCertPath:     tlsCert,
				TLSKeyPath:      tlsKey,
				EnableMDNS:      enableMDNS,
				CASMaxDiskBytes: casMaxGB * 1024 * 1024 * 1024,
				OnReady: func(baseURL, tlsFP, adminToken, joinPIN string) {
					printManagerReadyBanner(out, baseURL, tlsFP, adminToken, joinPIN)

					hc, err := buildHTTPClient("", tlsFP, tlsFP == "" && strings.HasPrefix(baseURL, "https://"), 60*time.Second)
					if err != nil {
						_, _ = fmt.Fprintf(errOut, "[up] HTTP client setup failed: %v\n", err)
						return
					}

					// Start local Companion IPC bridge for Blender Extension.
					if !noCompanion {
						cs, cerr := companion.NewCompanionServer(companion.Config{
							ManagerURL:        baseURL,
							ManagerToken:      adminToken,
							SocketPath:        companionUDS,
							ListenAddr:        companionListen,
							SecretFilePath:    companionTokenFile,
							DiscoveryFilePath: companionDiscoveryFile,
							HTTPClient:        hc,
						})
						if cerr != nil {
							_, _ = fmt.Fprintf(errOut, "[up] companion init error: %v\n", cerr)
						} else if ep, serr := cs.Start(subCtx); serr != nil {
							_, _ = fmt.Fprintf(errOut, "[up] companion start error: %v\n", serr)
						} else {
							cleanupMu.Lock()
							compSrv = cs
							cleanupMu.Unlock()
							_, _ = fmt.Fprintf(out, "  Local Companion: %s (%s)\n", ep.Address, ep.Transport)
						}
					}

					// Start local WorkerAgent + owner-first TrayController.
					if !noWorker {
						wid := workerID
						if wid == "" {
							host, _ := os.Hostname()
							if host == "" {
								host = "local"
							}
							wid = "wrk-" + host
						}

						workerTok := adminToken
						if joinPIN != "" {
							if exchanged, jerr := exchangeWorkerJoin(subCtx, hc, baseURL, "", joinPIN, wid); jerr == nil && exchanged != "" {
								workerTok = exchanged
							}
						}

						initPol := tray.DefaultPolicy()
						if !idleOnly {
							initPol.Mode = tray.ModeActive
						}
						initPol.VRAMReservedUserMB = vramReserveMB
						initPol.CPUThreadLimit = cpuThreads
						initPol.AllowAutoexec = allowAutoexec

						execImpl, perr := buildWorkerExecutor(wid, blenderBin, scriptsDir, cacheDir, vramReserveMB, mockMode, mockProfile)
						if perr != nil {
							_, _ = fmt.Fprintf(errOut, "[up] worker executor error: %v\n", perr)
							return
						}

						ctrl, cerr := tray.NewTrayController(tray.TrayControllerConfig{
							WorkerID:      wid,
							PolicyPath:    policyFile,
							InitialPolicy: &initPol,
							ManagerURL:    baseURL,
							ManagerToken:  workerTok,
							HTTPClient:    hc,
						})
						if cerr != nil {
							_, _ = fmt.Fprintf(errOut, "[up] tray controller error: %v\n", cerr)
							return
						}

						if !noTray && trayListen != "" {
							ts, terr := tray.NewTrayServer(ctrl, tray.TrayServerConfig{ListenAddr: trayListen})
							if terr != nil {
								_, _ = fmt.Fprintf(errOut, "[up] tray server init error: %v\n", terr)
							} else if trayURL, serr := ts.Start(subCtx); serr != nil {
								_, _ = fmt.Fprintf(errOut, "[up] tray server start error: %v\n", serr)
							} else {
								cleanupMu.Lock()
								traySrv = ts
								cleanupMu.Unlock()
								_, _ = fmt.Fprintf(out, "  Worker Tray UI:  %s\n", trayURL)
							}
						}

						agent, aerr := worker.NewWorkerAgent(worker.WorkerAgentConfig{
							WorkerID:    wid,
							ManagerURL:  baseURL,
							BearerToken: workerTok,
							CacheDir:    cacheDir,
							Executor:    execImpl,
							Policy:      ctrl.PolicyEngine(),
							HTTPClient:  hc,
						})
						if aerr != nil {
							_, _ = fmt.Fprintf(errOut, "[up] worker agent init error: %v\n", aerr)
							return
						}
						_, _ = fmt.Fprintf(out, "  Local Worker:    %s (mode=%s, mock=%v)\n", wid, ctrl.Policy().Mode, mockMode)
						subWG.Add(1)
						go func() {
							defer subWG.Done()
							if err := agent.Run(subCtx); err != nil && !errors.Is(err, context.Canceled) {
								_, _ = fmt.Fprintf(errOut, "[up] local worker stopped: %v\n", err)
							}
						}()
					}
				},
			}

			return RunManagerFunc(ctx, cfg)
		},
	}

	cmd.Flags().StringVar(&listenAddr, "listen", fmt.Sprintf(":%d", protocol.DefaultManagerPort), "Manager listen address (host:port)")
	cmd.Flags().StringVar(&dataDir, "data-dir", defaultRayFlockDataDir(), "Manager state & CAS storage directory")
	cmd.Flags().BoolVar(&insecureHTTP, "insecure-http", false, "Serve plain HTTP instead of TLS (dev/local labs only)")
	cmd.Flags().StringVar(&tlsCert, "tls-cert", "", "Path to TLS certificate PEM")
	cmd.Flags().StringVar(&tlsKey, "tls-key", "", "Path to TLS private key PEM")
	cmd.Flags().BoolVar(&enableMDNS, "mdns", true, "Advertise _rayflock._tcp.local. via mDNS")
	cmd.Flags().Int64Var(&casMaxGB, "cas-max-gb", 50, "Maximum CAS disk quota in GiB")

	cmd.Flags().StringVar(&workerID, "worker-id", "", "Local worker ID (defaults to wrk-<hostname>)")
	cmd.Flags().StringVar(&blenderBin, "blender", "", "Path to Blender executable")
	cmd.Flags().StringVar(&scriptsDir, "blender-scripts-dir", "", "Path to RayFlock blender/ scripts root directory")
	cmd.Flags().StringVar(&cacheDir, "cache-dir", filepath.Join(os.TempDir(), "rayflock-worker-cache"), "Local worker CAS/sandbox cache directory")
	cmd.Flags().BoolVar(&mockMode, "mock", false, "Use MockBlenderExecutor instead of spawning real Blender")
	cmd.Flags().StringVar(&mockProfile, "mock-profile", "blackwell", "Mock hardware profile: blackwell, macstudio, or laptop")
	cmd.Flags().BoolVar(&idleOnly, "idle-only", true, "Run local worker in owner-first Idle-Only mode")
	cmd.Flags().Int64Var(&vramReserveMB, "vram-reserve-mb", tray.DefaultVRAMReservedUserMB, "Desktop VRAM headroom reserved for local owner (MB)")
	cmd.Flags().IntVar(&cpuThreads, "cpu-threads", 0, "CPU thread limit (0 = auto)")
	cmd.Flags().BoolVar(&allowAutoexec, "allow-autoexec", false, "Opt-in to running Admin Ed25519-signed Blender scripts")
	cmd.Flags().StringVar(&policyFile, "policy-file", "", "Optional path to persist tray_policy.json (0600)")

	cmd.Flags().StringVar(&companionListen, "companion-listen", "127.0.0.1:0", "Loopback HTTP listen address for Local Companion")
	cmd.Flags().StringVar(&companionUDS, "companion-uds", "", "Optional Unix Domain Socket path for Local Companion")
	cmd.Flags().StringVar(&companionTokenFile, "companion-token-file", "", "Optional 0600 file path for Local Companion IPC token")
	cmd.Flags().StringVar(&companionDiscoveryFile, "companion-discovery-file", "", "Optional 0600 JSON discovery metadata path for Blender Extension")
	cmd.Flags().StringVar(&trayListen, "tray-listen", "127.0.0.1:0", "Loopback listen address for Worker Tray Control UI")
	cmd.Flags().BoolVar(&noWorker, "no-worker", false, "Disable embedded local Worker")
	cmd.Flags().BoolVar(&noCompanion, "no-companion", false, "Disable embedded Local Companion")
	cmd.Flags().BoolVar(&noTray, "no-tray", false, "Disable embedded Worker Tray UI")
	return cmd
}

func newWorkerCmd() *cobra.Command {
	var conn clientConnOpts
	var joinToken string
	var pin string
	var workerID string
	var blenderBin string
	var scriptsDir string
	var cacheDir string
	var mockMode bool
	var mockProfile string
	var idleOnly bool
	var drainMode bool
	var vramReserveMB int64
	var cpuThreads int
	var allowAutoexec bool
	var trayListen string
	var policyFile string

	cmd := &cobra.Command{
		Use:   "worker",
		Short: "Run a RayFlock Worker node connecting to Manager over WebSocket",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signalContext(cmd.Context())
			defer stop()

			baseURL, tlsFP, err := conn.resolveManagerURL(ctx)
			if err != nil {
				return err
			}
			hc, err := buildHTTPClient(conn.CACertPath, tlsFP, conn.InsecureTLS, 60*time.Second)
			if err != nil {
				return err
			}

			if workerID == "" {
				host, _ := os.Hostname()
				if host == "" {
					host = "worker"
				}
				workerID = "wrk-" + host
			}

			bearerToken := conn.resolveToken()
			if bearerToken == "" && (joinToken != "" || pin != "") {
				tok, err := exchangeWorkerJoin(ctx, hc, baseURL, joinToken, pin, workerID)
				if err != nil {
					return fmt.Errorf("worker join exchange failed: %w", err)
				}
				bearerToken = tok
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Joined Manager as %s (received worker credential)\n", workerID)
			}

			initPol := tray.DefaultPolicy()
			switch {
			case drainMode:
				initPol.Mode = tray.ModeDrain
			case idleOnly:
				initPol.Mode = tray.ModeIdleOnly
			default:
				initPol.Mode = tray.ModeActive
			}
			initPol.VRAMReservedUserMB = vramReserveMB
			initPol.CPUThreadLimit = cpuThreads
			initPol.AllowAutoexec = allowAutoexec

			ctrl, err := tray.NewTrayController(tray.TrayControllerConfig{
				WorkerID:      workerID,
				PolicyPath:    policyFile,
				InitialPolicy: &initPol,
				ManagerURL:    baseURL,
				ManagerToken:  bearerToken,
				HTTPClient:    hc,
			})
			if err != nil {
				return err
			}

			// Apply explicit CLI flags on top of any loaded policy file if explicitly set by user.
			var patch tray.TrayPolicyPatch
			needsPatch := false
			if cmd.Flags().Changed("drain") && drainMode {
				m := tray.ModeDrain
				patch.Mode = &m
				needsPatch = true
			} else if cmd.Flags().Changed("idle-only") {
				m := tray.ModeActive
				if idleOnly {
					m = tray.ModeIdleOnly
				}
				patch.Mode = &m
				needsPatch = true
			}
			if cmd.Flags().Changed("vram-reserve-mb") {
				v := vramReserveMB
				patch.VRAMReservedUserMB = &v
				needsPatch = true
			}
			if cmd.Flags().Changed("cpu-threads") {
				c := cpuThreads
				patch.CPUThreadLimit = &c
				needsPatch = true
			}
			if cmd.Flags().Changed("allow-autoexec") {
				a := allowAutoexec
				patch.AllowAutoexec = &a
				needsPatch = true
			}
			if needsPatch {
				if _, err := ctrl.UpdatePolicy(ctx, patch); err != nil {
					return err
				}
			}

			var traySrv *tray.TrayServer
			if trayListen != "" {
				traySrv, err = tray.NewTrayServer(ctrl, tray.TrayServerConfig{ListenAddr: trayListen})
				if err != nil {
					return err
				}
				trayURL, err := traySrv.Start(ctx)
				if err != nil {
					return err
				}
				defer func() { _ = traySrv.Close() }()
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Worker Tray Control UI: %s\n", trayURL)
			}

			execImpl, err := buildWorkerExecutor(workerID, blenderBin, scriptsDir, cacheDir, vramReserveMB, mockMode, mockProfile)
			if err != nil {
				return err
			}

			agent, err := worker.NewWorkerAgent(worker.WorkerAgentConfig{
				WorkerID:    workerID,
				ManagerURL:  baseURL,
				BearerToken: bearerToken,
				CacheDir:    cacheDir,
				Executor:    execImpl,
				Policy:      ctrl.PolicyEngine(),
				HTTPClient:  hc,
			})
			if err != nil {
				return err
			}

			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Starting RayFlock Worker %s -> %s (mode=%s, mock=%v)\n",
				workerID, baseURL, ctrl.Policy().Mode, mockMode)
			err = agent.Run(ctx)
			if errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		},
	}

	addConnFlags(cmd, &conn)
	cmd.Flags().StringVar(&joinToken, "join-token", "", "Single-use rf_join_ token to exchange for a worker token")
	cmd.Flags().StringVar(&pin, "pin", "", "6-digit Manager pairing PIN to exchange for a worker token")
	cmd.Flags().StringVar(&workerID, "worker-id", "", "Explicit worker ID (defaults to wrk-<hostname>)")
	cmd.Flags().StringVar(&blenderBin, "blender", "", "Path to Blender executable")
	cmd.Flags().StringVar(&scriptsDir, "blender-scripts-dir", "", "Path to RayFlock blender/ scripts root directory")
	cmd.Flags().StringVar(&cacheDir, "cache-dir", filepath.Join(os.TempDir(), "rayflock-worker-cache"), "Worker CAS/sandbox cache directory")
	cmd.Flags().BoolVar(&mockMode, "mock", false, "Run with MockBlenderExecutor (for cluster/CI simulation)")
	cmd.Flags().StringVar(&mockProfile, "mock-profile", "blackwell", "Mock hardware profile: blackwell, macstudio, or laptop")
	cmd.Flags().BoolVar(&idleOnly, "idle-only", true, "Yield active tasks in <500ms on mouse/keyboard activity (0-strike)")
	cmd.Flags().BoolVar(&drainMode, "drain", false, "Start in graceful drain mode (finish active slice then pause)")
	cmd.Flags().Int64Var(&vramReserveMB, "vram-reserve-mb", tray.DefaultVRAMReservedUserMB, "Desktop VRAM headroom reserved for owner (MB)")
	cmd.Flags().IntVar(&cpuThreads, "cpu-threads", 0, "Maximum CPU threads for rendering (0 = auto)")
	cmd.Flags().BoolVar(&allowAutoexec, "allow-autoexec", false, "Local opt-in to allow Ed25519-signed Blender autoexec scripts (default false)")
	cmd.Flags().StringVar(&trayListen, "tray-listen", "", "Optional loopback listen address (e.g. 127.0.0.1:8445) to host Worker Tray UI")
	cmd.Flags().StringVar(&policyFile, "policy-file", "", "Optional tray_policy.json path (0600)")
	return cmd
}

func newCompanionCmd() *cobra.Command {
	var conn clientConnOpts
	var udsPath string
	var listenAddr string
	var tokenFile string
	var discoveryFile string
	var frameDir string
	var ipcToken string
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "companion",
		Short: "Start the local-only RayFlock Companion IPC bridge for the Blender Extension",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signalContext(cmd.Context())
			defer stop()

			baseURL, tlsFP, err := conn.resolveManagerURL(ctx)
			if err != nil {
				return err
			}
			hc, err := buildHTTPClient(conn.CACertPath, tlsFP, conn.InsecureTLS, 60*time.Second)
			if err != nil {
				return err
			}

			srv, err := companion.NewCompanionServer(companion.Config{
				ManagerURL:        baseURL,
				ManagerToken:      conn.resolveToken(),
				SocketPath:        udsPath,
				ListenAddr:        listenAddr,
				IPCToken:          ipcToken,
				SecretFilePath:    tokenFile,
				DiscoveryFilePath: discoveryFile,
				FrameCacheDir:     frameDir,
				HTTPClient:        hc,
			})
			if err != nil {
				return err
			}
			ep, err := srv.Start(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = srv.Close() }()

			if asJSON {
				if err := writeJSONOut(cmd.OutOrStdout(), ep); err != nil {
					return err
				}
			} else {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "RayFlock Local Companion listening:\n")
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Transport:  %s\n", ep.Transport)
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Address:    %s\n", ep.Address)
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  IPC Token:  %s\n", ep.Token)
				if ep.SecretFilePath != "" {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Token File: %s\n", ep.SecretFilePath)
				}
			}

			<-ctx.Done()
			return nil
		},
	}

	addConnFlags(cmd, &conn)
	cmd.Flags().StringVar(&udsPath, "uds", "", "Bind local Unix Domain Socket path (mode 0600)")
	cmd.Flags().StringVar(&listenAddr, "listen", "127.0.0.1:0", "Bind loopback TCP address when --uds is empty")
	cmd.Flags().StringVar(&tokenFile, "token-file", "", "Write per-run IPC bearer token to file (mode 0600)")
	cmd.Flags().StringVar(&discoveryFile, "discovery-file", "", "Write Companion connection discovery JSON (mode 0600)")
	cmd.Flags().StringVar(&frameDir, "frame-dir", "", "Directory for atomic live-viewport frame cache files")
	cmd.Flags().StringVar(&ipcToken, "ipc-token", "", "Explicit IPC bearer secret (auto-generated if empty)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output startup endpoint metadata as JSON")
	return cmd
}

func newTrayCmd() *cobra.Command {
	var conn clientConnOpts
	var listenAddr string
	var policyFile string
	var workerID string
	var apiToken string

	cmd := &cobra.Command{
		Use:   "tray",
		Short: "Start the cross-platform Worker Tray controller and owner-first local control dashboard",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signalContext(cmd.Context())
			defer stop()

			var baseURL string
			var hc *http.Client
			var err error
			if strings.TrimSpace(conn.ManagerURL) != "" || strings.TrimSpace(os.Getenv("RAYFLOCK_MANAGER")) != "" {
				var tlsFP string
				baseURL, tlsFP, err = conn.resolveManagerURL(ctx)
				if err != nil {
					return err
				}
				hc, err = buildHTTPClient(conn.CACertPath, tlsFP, conn.InsecureTLS, 15*time.Second)
				if err != nil {
					return err
				}
			}

			if workerID == "" {
				host, _ := os.Hostname()
				if host == "" {
					host = "worker"
				}
				workerID = "wrk-" + host
			}
			if policyFile == "" {
				policyFile = tray.DefaultPolicyPath()
			}

			ctrl, err := tray.NewTrayController(tray.TrayControllerConfig{
				WorkerID:     workerID,
				PolicyPath:   policyFile,
				ManagerURL:   baseURL,
				ManagerToken: conn.resolveToken(),
				HTTPClient:   hc,
			})
			if err != nil {
				return err
			}

			srv, err := tray.NewTrayServer(ctrl, tray.TrayServerConfig{
				ListenAddr: listenAddr,
				APIToken:   apiToken,
			})
			if err != nil {
				return err
			}
			trayURL, err := srv.Start(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = srv.Close() }()

			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "RayFlock Worker Tray running:\n")
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Dashboard:   %s\n", trayURL)
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Worker ID:   %s\n", workerID)
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Policy File: %s (mode 0600)\n", policyFile)
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Owner Mode:  %s\n", ctrl.Policy().Mode)
			<-ctx.Done()
			return nil
		},
	}

	addConnFlags(cmd, &conn)
	cmd.Flags().StringVar(&listenAddr, "listen", "127.0.0.1:8445", "Loopback HTTP listen address for the Tray Control UI")
	cmd.Flags().StringVar(&policyFile, "policy-file", "", "Path to persisted tray_policy.json (default OS user config dir)")
	cmd.Flags().StringVar(&workerID, "worker-id", "", "Worker ID for syncing owner policy to Manager")
	cmd.Flags().StringVar(&apiToken, "api-token", "", "Optional bearer token protecting /tray/api/*")
	return cmd
}

func buildWorkerExecutor(
	workerID, blenderBin, scriptsDir, cacheDir string,
	vramReserveMB int64,
	mockMode bool,
	mockProfile string,
) (contracts.BlenderExecutor, error) {
	if mockMode {
		var profile worker.MockHardwareProfile
		switch strings.ToLower(strings.TrimSpace(mockProfile)) {
		case "", "blackwell":
			profile = worker.ProfileBlackwell24GB
		case "macstudio", "mac-studio", "apple":
			profile = worker.ProfileMacStudio64GB
		case "laptop":
			profile = worker.ProfileLaptop8GB
		default:
			return nil, fmt.Errorf("unknown --mock-profile %q (want blackwell, macstudio, or laptop)", mockProfile)
		}
		return worker.NewMockBlenderExecutor(worker.MockExecutorConfig{
			WorkerID: workerID,
			Profile:  profile,
		}), nil
	}

	return worker.NewSubprocessBlenderExecutor(worker.SubprocessExecutorConfig{
		WorkerID:      workerID,
		BlenderBinary: blenderBin,
		ScriptsDir:    scriptsDir,
		WorkDir:       cacheDir,
		UserReserveMB: vramReserveMB,
	}), nil
}

func exchangeWorkerJoin(ctx context.Context, hc *http.Client, baseURL, joinToken, pin, workerID string) (string, error) {
	pub, _, err := auth.GenerateEd25519Keypair()
	if err != nil {
		return "", err
	}
	payload := map[string]any{
		"worker_id":      workerID,
		"pubkey_ed25519": base64.StdEncoding.EncodeToString(ed25519.PublicKey(pub)),
	}
	if joinToken != "" {
		payload["join_token"] = joinToken
	}
	if pin != "" {
		payload["pin"] = pin
	}
	var resp struct {
		WorkerToken string `json:"worker_token"`
		Token       string `json:"token"`
	}
	if _, _, err := doJSONRequest(ctx, hc, baseURL, joinToken, http.MethodPost, "/api/v1/nodes/join", payload, &resp); err != nil {
		return "", err
	}
	if resp.WorkerToken != "" {
		return resp.WorkerToken, nil
	}
	if resp.Token != "" {
		return resp.Token, nil
	}
	return "", errors.New("manager /api/v1/nodes/join returned empty worker token")
}

func printManagerReadyBanner(out interface{ Write([]byte) (int, error) }, baseURL, tlsFP, adminToken, joinPIN string) {
	_, _ = fmt.Fprintln(out, "============================================================")
	_, _ = fmt.Fprintln(out, "  RayFlock Manager Ready")
	_, _ = fmt.Fprintln(out, "============================================================")
	_, _ = fmt.Fprintf(out, "  Monitor URL:     %s\n", baseURL)
	if tlsFP != "" {
		_, _ = fmt.Fprintf(out, "  TLS TOFU FP:     %s\n", tlsFP)
	}
	if adminToken != "" {
		_, _ = fmt.Fprintf(out, "  Admin Token:     %s\n", adminToken)
	}
	if joinPIN != "" {
		_, _ = fmt.Fprintf(out, "  6-Digit JoinPIN: %s\n", joinPIN)
	}
	_, _ = fmt.Fprintln(out, "============================================================")
}

func defaultRayFlockDataDir() string {
	dir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(dir) == "" {
		return filepath.Join(os.TempDir(), "rayflock-data")
	}
	return filepath.Join(dir, "rayflock", "manager")
}
