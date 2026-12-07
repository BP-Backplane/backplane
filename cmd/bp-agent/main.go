// Command bp-agent runs the Backplane node probe agent.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"git.itouc.cn/Backplane/backplane/internal/agent"
)

var version = "0.1.0-dev"

func main() {
	masterURL := flag.String("master", "http://127.0.0.1:8080", "Master control plane URL")
	token := flag.String("token", "", "Enrollment token for initial registration")
	stateDir := flag.String("state-dir", "./data/agent", "Directory to persist node credentials")
	hbInterval := flag.Duration("heartbeat-interval", 0, "Override heartbeat interval (0 uses Master default)")
	flag.Parse()

	logger := log.New(os.Stdout, "[bp-agent] ", log.LstdFlags)

	client, err := agent.NewClient(agent.Config{
		MasterURL:         *masterURL,
		EnrollToken:       *token,
		StateDir:          *stateDir,
		AgentVersion:      version,
		HeartbeatInterval: *hbInterval,
		Logger:            logger,
	})
	if err != nil {
		logger.Fatalf("init agent: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := client.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		logger.Fatalf("agent exited with error: %v", err)
	}
	logger.Println("agent stopped cleanly")
}
