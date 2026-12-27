package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/mdp/qrterminal"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// buildCommit is injected at build time via -ldflags "-X main.buildCommit=...".
var buildCommit = "dev"

func main() {
	cfg := loadBridgeConfigFromEnv()
	captions := newCaptionWaiters()

	rootCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()
	bg := newBGTracker(rootCtx)

	// Set up logger
	logger := newRedactingLogger(waLog.Stdout("Client", "INFO", true))
	logger.Infof("Starting WhatsApp client...")

	if cfg.Offline {
		messageStore, err := NewMessageStore(cfg.StoreDir)
		if err != nil {
			logger.Errorf("Failed to initialize message store: %v", err)
			os.Exit(1)
		}
		closeMessageStoreOnExit := true
		defer func() {
			if closeMessageStoreOnExit {
				_ = messageStore.Close()
			}
		}()

		srv, err := startManagedRESTServer(nil, messageStore, cfg, captions)
		if err != nil {
			logger.Errorf("Failed to start REST API server: %v", err)
			_ = messageStore.Close()
			os.Exit(1)
		}

		fmt.Printf("Offline REST server is running on http://%s. Press Ctrl+C to exit.\n", srv.ln.Addr().String())
		<-rootCtx.Done()
		stopSignals()
		if !shutdownBridge(srv, bg, nil, func() { _ = messageStore.Close() }, defaultShutdownTimeout) {
			closeMessageStoreOnExit = false
			logger.Warnf("Shutdown timed out waiting for active work")
		}
		return
	}

	// Create database connection for storing session data
	dbLog := newRedactingLogger(waLog.Stdout("Database", "INFO", true))

	container, err := openWhatsAppSessionStore(rootCtx, cfg.StoreDir, dbLog)
	if err != nil {
		logger.Errorf("Failed to connect to database: %v", err)
		return
	}
	var closeContainerOnce sync.Once
	closeContainer := func() {
		closeContainerOnce.Do(func() {
			_ = container.Close()
		})
	}
	closeContainerOnExit := true
	defer func() {
		if closeContainerOnExit {
			closeContainer()
		}
	}()

	// Get device store - This contains session information
	deviceStore, err := container.GetFirstDevice(rootCtx)
	if err != nil {
		if err == sql.ErrNoRows {
			// No device exists, create one
			deviceStore = container.NewDevice()
			logger.Infof("Created new device")
		} else {
			logger.Errorf("Failed to get device: %v", err)
			return
		}
	}

	// Create client instance
	client := whatsmeow.NewClient(deviceStore, logger)
	client.EmitAppStateEventsOnFullSync = true
	if client == nil {
		logger.Errorf("Failed to create WhatsApp client")
		return
	}

	// Initialize message store
	messageStore, err := NewMessageStore(cfg.StoreDir)
	if err != nil {
		logger.Errorf("Failed to initialize message store: %v", err)
		return
	}
	closeMessageStoreOnExit := true
	defer func() {
		if closeMessageStoreOnExit {
			_ = messageStore.Close()
		}
	}()

	// Setup event handling for messages and history sync
	handlerID := client.AddEventHandler(func(evt interface{}) {
		switch v := evt.(type) {
		case *events.Message:
			// Process regular messages
			handleMessage(client, messageStore, v, logger, captions)

		case *events.HistorySync:
			// Process history sync events
			handleHistorySyncContext(rootCtx, client, messageStore, v, logger, captions)

		case *events.AppState:
			if len(v.Index) >= 2 && v.Index[0] == "lock" {
				chatJID := v.Index[1]
				action := v.GetLockChatAction()
				if action != nil {
					locked := action.GetLocked()
					resolvedJID := chatJID
					parsedJID, err := types.ParseJID(chatJID)
					if err == nil {
						resolvedJID = resolveToPN(client, parsedJID).String()
					}
					logger.Infof("Chat %s (resolved: %s) lock status changed to: %v", maskJID(chatJID), maskJID(resolvedJID), locked)
					if err := messageStore.SetChatLocked(resolvedJID, locked); err != nil {
						logger.Warnf("Failed to update lock status for %s: %s", maskJID(resolvedJID), redactErr(err))
					}
					if resolvedJID != chatJID {
						if err := messageStore.SetChatLocked(chatJID, locked); err != nil {
							logger.Warnf("Failed to update lock status for %s: %s", maskJID(chatJID), redactErr(err))
						}
					}
				}
			}

		case *events.Connected:
			logger.Infof("Connected to WhatsApp")
			if client.IsLoggedIn() || (client.Store != nil && client.Store.ID != nil) {
				if err := removePairingQR(cfg.StoreDir); err != nil {
					logger.Warnf("Failed to remove pairing QR file: %v", err)
				}
			}
			// Migrate any @lid JIDs from previous syncs to @s.whatsapp.net
			bg.Go(func(ctx context.Context) {
				migrateLidJIDs(ctx, client, messageStore, logger)
			})
			// Request history sync to backfill chats with few stored messages
			bg.Go(func(ctx context.Context) {
				requestHistorySync(ctx, client, messageStore)
			})
			bg.Go(func(ctx context.Context) {
				syncContactNames(ctx, client, messageStore, logger)
			})
			// Fetch app state to get current lock status for all chats
			bg.Go(func(ctx context.Context) {
				if !sleepContext(ctx, 3*time.Second) {
					return
				}
				logger.Infof("Fetching app state for lock status...")
				err := client.FetchAppState(ctx, appstate.WAPatchRegularLow, true, false)
				if err != nil {
					if ctx.Err() == nil {
						logger.Warnf("Failed to fetch app state for lock status: %v", err)
					}
				} else {
					logger.Infof("App state fetch complete")
				}
			})

		case *events.LoggedOut:
			logger.Warnf("Device logged out, please scan QR code to log in again")
		}
	})

	connLife := newConnectionLifetime(rootCtx)
	defer connLife.Cancel()

	disconnectClient := func() {
		client.RemoveEventHandler(handlerID)
		connLife.Cancel()
		client.Disconnect()
	}
	closeStores := func() {
		_ = messageStore.Close()
		closeContainer()
	}
	runShutdown := func(s *managedHTTPServer) {
		if !shutdownBridge(s, bg, disconnectClient, closeStores, defaultShutdownTimeout) {
			closeMessageStoreOnExit = false
			closeContainerOnExit = false
			logger.Warnf("Shutdown timed out waiting for active work")
		}
	}

	// Create channel to track connection success
	connected := make(chan bool, 1)

	// Connect to WhatsApp
	if client.Store.ID == nil {
		// No ID stored, this is a new client, need to pair with phone
		qrChan, _ := client.GetQRChannel(rootCtx)
		err = client.ConnectContext(connLife.Context())
		if err != nil {
			if rootCtx.Err() != nil {
				stopSignals()
				_ = removePairingQR(cfg.StoreDir)
				runShutdown(nil)
				return
			}
			logger.Errorf("Failed to connect: %v", err)
			return
		}

		// Print QR code for pairing with phone; ensure last-qr.txt is removed once pairing finishes or exits.
		if consumePairingQRContext(
			rootCtx,
			cfg.StoreDir,
			qrChan,
			func(code string) {
				fmt.Println("\nScan this QR code with your WhatsApp app:")
				qrterminal.GenerateHalfBlock(code, qrterminal.L, os.Stdout)
			},
			func(op string, err error) {
				logger.Warnf("Failed to %s pairing QR file: %v", op, err)
			},
		) {
			connected <- true
		}

		// Wait for connection
		select {
		case <-connected:
			fmt.Println("\nSuccessfully connected and authenticated!")
		case <-rootCtx.Done():
			stopSignals()
			_ = removePairingQR(cfg.StoreDir)
			runShutdown(nil)
			return
		case <-time.After(3 * time.Minute):
			_ = removePairingQR(cfg.StoreDir)
			logger.Errorf("Timeout waiting for QR code scan")
			runShutdown(nil)
			return
		}
	} else {
		// Already logged in, remove any stale pairing QR and connect
		if err := removePairingQR(cfg.StoreDir); err != nil {
			logger.Warnf("Failed to remove stale pairing QR file: %v", err)
		}
		err = client.ConnectContext(connLife.Context())
		if err != nil {
			if rootCtx.Err() != nil {
				stopSignals()
				runShutdown(nil)
				return
			}
			logger.Errorf("Failed to connect: %v", err)
			return
		}
		connected <- true
	}

	// Wait a moment for connection to stabilize
	if !sleepContext(rootCtx, 2*time.Second) {
		stopSignals()
		runShutdown(nil)
		return
	}

	if !client.IsConnected() {
		logger.Errorf("Failed to establish stable connection")
		runShutdown(nil)
		return
	}

	// Keep the established WhatsApp socket alive across HTTP drain on SIGINT/SIGTERM;
	// connLife is cancelled only at the explicit disconnectClient step.
	if !connLife.DetachFromStartup() {
		stopSignals()
		runShutdown(nil)
		return
	}

	fmt.Println("\n✓ Connected to WhatsApp! Type 'help' for commands.")

	// Start REST API server. In production (non-offline) mode, keep WhatsApp
	// event ingestion running even if the REST listener fails to bind.
	srv, err := startManagedRESTServer(client, messageStore, cfg, captions)
	if err != nil {
		logger.Errorf("Failed to start REST API server on 127.0.0.1:%d (WhatsApp ingestion will continue): %v", cfg.Port, err)
	}

	if srv != nil {
		fmt.Println("REST server is running. Press Ctrl+C to disconnect and exit.")
	} else {
		fmt.Println("WhatsApp client is running without REST server. Press Ctrl+C to disconnect and exit.")
	}

	<-rootCtx.Done()
	stopSignals()
	fmt.Println("Disconnecting...")
	runShutdown(srv)
}
