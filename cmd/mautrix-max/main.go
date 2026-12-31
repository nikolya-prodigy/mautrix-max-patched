package main

import (
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/papaklim/mautrix-max/internal/bridge"
	"github.com/papaklim/mautrix-max/internal/logging"
	"github.com/rs/zerolog"
)

func main() {
	var (
		configFile    string
		regFile       string
		generateReg   bool
		homeserverURL string
		appserviceURL string
		port          int
		resetE2EE     bool
	)

	flag.StringVar(&configFile, "config", "config.yaml", "Path to config file")
	flag.StringVar(&configFile, "c", "config.yaml", "Path to config file (shorthand)")
	flag.StringVar(&regFile, "registration", "registration.yaml", "Path to output registration.yaml file")
	flag.StringVar(&regFile, "r", "registration.yaml", "Path to output registration.yaml file (shorthand)")
	flag.BoolVar(&generateReg, "generate-registration", false, "Generate Synapse registration.yaml and exit")
	flag.BoolVar(&generateReg, "g", false, "Generate Synapse registration.yaml and exit (shorthand)")
	flag.StringVar(&homeserverURL, "homeserver", "", "Matrix Homeserver URL override")
	flag.StringVar(&appserviceURL, "appservice", "", "Appservice URL override")
	flag.IntVar(&port, "port", bridge.DefaultHttpPort, "Port to listen for Synapse HTTP requests")
	flag.BoolVar(&resetE2EE, "reset-e2ee", false, "Cleanly reset E2EE state on server and local DB")
	// Protect startup, YAML and registration errors before reading the config.
	logging.Setup("info", "console")
	flag.Parse()

	if generateReg {
		if err := bridge.GenerateRegistration(configFile, regFile); err != nil {
			log.Fatalf("Failed to generate registration: %v", err)
		}
		return
	}

	if lockFile, lErr := os.OpenFile("/tmp/mautrix-max.lock", os.O_CREATE|os.O_RDWR, 0666); lErr == nil {
		if lockErr := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); lockErr != nil {
			log.Fatalf("FATAL: Another instance of mautrix-max is already running! Aborting to prevent duplicate execution. Error: %v", lockErr)
		}
	}

	if err := bridge.LoadConfig(configFile); err != nil {
		log.Fatalf("[Main] Failed to load config %s: %v", configFile, err)
	}

	zlog := logging.Setup(bridge.AppConfig.Logging.Level, bridge.AppConfig.Logging.Format)
	bridge.SetDebugMode(zlog.GetLevel() <= zerolog.DebugLevel)

	log.Println("Starting mautrix-max bridge...")

	br := bridge.NewBridge(&bridge.AppConfig)
	if err := br.Init(homeserverURL, appserviceURL, port, resetE2EE); err != nil {
		log.Fatalf("[Bridge ERROR] Failed to initialize bridge: %v", err)
	}

	br.Start()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	<-sigCh

	br.Stop()
}
