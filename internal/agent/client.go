package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"

	"git.itouc.cn/Backplane/backplane/internal/hostinfo"
	"git.itouc.cn/Backplane/backplane/internal/topology"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// Config configures the Backplane agent client runtime.
type Config struct {
	MasterURL         string
	EnrollToken       string
	StateDir          string
	AgentVersion      string
	HeartbeatInterval time.Duration
	Logger            *log.Logger
}

var errAgentAuthRejected = errors.New("agent authentication rejected by master")

// Client manages node enrollment, WebSocket/Yamux tunnel lifecycle, and periodic reporting.
type Client struct {
	cfg           Config
	store         *CredentialStore
	httpClient    *http.Client
	logger        *log.Logger
	seq           atomic.Uint64
	rttMu         sync.Mutex
	pendingHB     map[uint64]time.Time
	lastLatencyMs float64

	hbIntervalSec   atomic.Int64
	topoIntervalSec atomic.Int64
	hbReloadCh      chan time.Duration
	topoReloadCh    chan time.Duration

	restartMu        sync.Mutex
	restartRequested bool
	runCancel        context.CancelFunc
}

// NewClient constructs an Agent Client.
func NewClient(cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.MasterURL) == "" {
		return nil, errors.New("master URL is required")
	}
	cfg.MasterURL = strings.TrimRight(cfg.MasterURL, "/")
	if cfg.AgentVersion == "" {
		cfg.AgentVersion = "0.1.0-dev"
	}
	if cfg.Logger == nil {
		cfg.Logger = log.Default()
	}
	c := &Client{
		cfg:          cfg,
		store:        NewCredentialStore(cfg.StateDir),
		httpClient:   &http.Client{Timeout: 15 * time.Second},
		logger:       cfg.Logger,
		pendingHB:    make(map[uint64]time.Time),
		hbReloadCh:   make(chan time.Duration, 1),
		topoReloadCh: make(chan time.Duration, 1),
	}
	c.topoIntervalSec.Store(30)
	return c, nil
}

// Run ensures the agent is enrolled and maintains a persistent reverse tunnel until ctx is cancelled.
func (c *Client) Run(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	c.restartMu.Lock()
	c.runCancel = cancel
	c.restartMu.Unlock()

	hostinfo.InitBMCDiscovery(c.cfg.StateDir, c.logger)
	creds, err := c.ensureEnrolled(runCtx)
	if err != nil {
		return err
	}

	hbInterval := c.cfg.HeartbeatInterval
	if hbInterval <= 0 {
		if creds.HeartbeatIntervalSec > 0 {
			hbInterval = time.Duration(creds.HeartbeatIntervalSec) * time.Second
		} else {
			hbInterval = 5 * time.Second
		}
	}
	c.hbIntervalSec.Store(int64(hbInterval.Seconds()))
	if c.topoIntervalSec.Load() <= 0 {
		c.topoIntervalSec.Store(30)
	}

	backoff := time.Second
	const maxBackoff = 30 * time.Second

	for {
		if runCtx.Err() != nil {
			if c.consumeRestartRequest() {
				reexecSelf(c.logger)
			}
			return runCtx.Err()
		}

		startedAt := time.Now()
		curHB := time.Duration(c.hbIntervalSec.Load()) * time.Second
		if curHB < 2*time.Second {
			curHB = hbInterval
		}
		err := c.connectAndServe(runCtx, creds, curHB)
		if runCtx.Err() != nil {
			if c.consumeRestartRequest() {
				reexecSelf(c.logger)
			}
			return runCtx.Err()
		}
		if time.Since(startedAt) >= 30*time.Second {
			backoff = time.Second
		}

		c.logger.Printf("tunnel disconnected (%v); reconnecting in %s", err, backoff)
		if !sleepWithContext(runCtx, backoff) {
			if c.consumeRestartRequest() {
				reexecSelf(c.logger)
			}
			return runCtx.Err()
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
		if errors.Is(err, errAgentAuthRejected) && c.cfg.EnrollToken != "" {
			c.logger.Printf("stored credentials rejected by master (401); clearing and re-enrolling")
			if clearErr := c.store.Clear(); clearErr != nil {
				c.logger.Printf("clear rejected credentials failed: %v", clearErr)
			}
			if newCreds, enrollErr := c.ensureEnrolled(runCtx); enrollErr != nil {
				c.logger.Printf("re-enroll failed: %v", enrollErr)
			} else {
				creds = newCreds
				backoff = time.Second
			}
		}
	}
}

// UpdateIntervals updates active heartbeat and topology intervals and notifies running tickers.
func (c *Client) UpdateIntervals(hbSec, topoSec int) {
	if hbSec >= 2 && hbSec <= 300 {
		c.hbIntervalSec.Store(int64(hbSec))
		d := time.Duration(hbSec) * time.Second
		select {
		case <-c.hbReloadCh:
		default:
		}
		c.hbReloadCh <- d
	}
	if topoSec >= 5 && topoSec <= 600 {
		c.topoIntervalSec.Store(int64(topoSec))
		d := time.Duration(topoSec) * time.Second
		select {
		case <-c.topoReloadCh:
		default:
		}
		c.topoReloadCh <- d
	}
}

func (c *Client) requestSelfRestart(reexec bool) {
	c.restartMu.Lock()
	c.restartRequested = reexec
	cancel := c.runCancel
	c.restartMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (c *Client) consumeRestartRequest() bool {
	c.restartMu.Lock()
	defer c.restartMu.Unlock()
	req := c.restartRequested
	c.restartRequested = false
	return req
}

func (c *Client) ensureEnrolled(ctx context.Context) (*Credentials, error) {
	creds, err := c.store.Load()
	if err != nil {
		return nil, err
	}
	if creds != nil {
		storedMaster := strings.TrimRight(strings.TrimSpace(creds.MasterURL), "/")
		if storedMaster != "" && !strings.EqualFold(storedMaster, c.cfg.MasterURL) && c.cfg.EnrollToken != "" {
			c.logger.Printf("stored credentials belong to master %s (current: %s); clearing stale credentials to re-enroll", storedMaster, c.cfg.MasterURL)
			if clearErr := c.store.Clear(); clearErr != nil {
				return nil, fmt.Errorf("clear stale credentials: %w", clearErr)
			}
			creds = nil
		}
	}
	if creds != nil {
		c.logger.Printf("loaded existing credentials for node_id=%s", creds.NodeID)
		return creds, nil
	}
	if c.cfg.EnrollToken == "" {
		return nil, errors.New("node is not enrolled yet: --token is required for initial registration")
	}

	summary := hostinfo.CollectSummary()
	reqBody := protocol.EnrollRequest{
		Token:        c.cfg.EnrollToken,
		AgentVersion: c.cfg.AgentVersion,
		Host:         summary,
	}
	rawReq, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.MasterURL+"/api/v1/enroll", bytes.NewReader(rawReq))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("enroll request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusCreated {
		return nil, fmt.Errorf("enroll rejected (status %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var enrollResp protocol.EnrollResponse
	if err := json.Unmarshal(body, &enrollResp); err != nil {
		return nil, fmt.Errorf("parse enroll response: %w", err)
	}

	creds = &Credentials{
		MasterURL:            c.cfg.MasterURL,
		NodeID:               enrollResp.NodeID,
		NodeSecret:           enrollResp.NodeSecret,
		HeartbeatIntervalSec: enrollResp.HeartbeatIntervalSec,
	}
	if err := c.store.Save(creds); err != nil {
		return nil, err
	}
	c.logger.Printf("enrolled successfully: node_id=%s", creds.NodeID)
	return creds, nil
}

func (c *Client) connectAndServe(ctx context.Context, creds *Credentials, hbInterval time.Duration) error {
	wsURL, err := buildWSURL(c.cfg.MasterURL, "/api/v1/agent/connect")
	if err != nil {
		return err
	}

	headers := http.Header{}
	headers.Set(protocol.HeaderNodeID, creds.NodeID)
	headers.Set(protocol.HeaderNodeSecret, creds.NodeSecret)

	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	ws, resp, err := dialer.DialContext(ctx, wsURL, headers)
	if err != nil {
		if resp != nil {
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
			if resp.StatusCode == http.StatusUnauthorized {
				return fmt.Errorf("%w: websocket dial failed (status %d): %v", errAgentAuthRejected, resp.StatusCode, err)
			}
			return fmt.Errorf("websocket dial failed (status %d): %w", resp.StatusCode, err)
		}
		return fmt.Errorf("websocket dial failed: %w", err)
	}

	connCtx, cancelConn := context.WithCancel(ctx)
	defer cancelConn()

	session, err := yamux.Client(protocol.NewWSNetConn(ws), protocol.DefaultYamuxConfig())
	if err != nil {
		_ = ws.Close()
		return fmt.Errorf("yamux client init failed: %w", err)
	}
	defer func() { _ = session.Close() }()

	// Ensure cancellation unblocks Yamux/WebSocket reads & Accept calls immediately
	// rather than waiting on TCP/heartbeat timeouts (important for Windows SCM stop).
	go func() {
		<-connCtx.Done()
		_ = session.Close()
		_ = ws.Close()
	}()

	stream, err := session.OpenStream()
	if err != nil {
		return fmt.Errorf("open control stream: %w", err)
	}
	defer func() { _ = stream.Close() }()

	c.logger.Printf("connected to master %s as node_id=%s", c.cfg.MasterURL, creds.NodeID)

	// Send initial host summary, hardware topology snapshot, and heartbeat without holding sendMu during collection.
	var sendMu sync.Mutex
	summary := hostinfo.CollectSummary()
	lastBMC := summary.BMC
	initReport := topology.CollectNodeSnapshot(creds.NodeID, summary)
	initHB := c.collectHeartbeatPayload(creds.NodeID)

	sendMu.Lock()
	if err := c.sendHostUpdate(stream, summary); err != nil {
		sendMu.Unlock()
		return err
	}
	if err := c.writeTopologyReport(stream, initReport); err != nil {
		sendMu.Unlock()
		return err
	}
	if err := c.writeHeartbeat(stream, initHB); err != nil {
		sendMu.Unlock()
		return err
	}
	sendMu.Unlock()

	go c.acceptMasterCommands(connCtx, session, creds, stream, &sendMu)

	readErrCh := make(chan error, 1)
	go func() {
		for {
			frame, err := protocol.ReadFrame(stream)
			if err != nil {
				readErrCh <- err
				return
			}
			if frame.Type == protocol.FrameAck {
				c.recordHeartbeatAck(frame.Seq)
			}
		}
	}()

	// Dedicated background goroutine for periodic topology/sensor refreshes
	// so heavy hardware probes never block the heartbeat loop or hold sendMu.
	topoErrCh := make(chan error, 1)
	go func() {
		topoInterval := time.Duration(c.topoIntervalSec.Load()) * time.Second
		if topoInterval < 5*time.Second {
			topoInterval = 30 * time.Second
		}
		topoTicker := time.NewTicker(topoInterval)
		defer topoTicker.Stop()
		lastBMCState := lastBMC
		for {
			select {
			case <-connCtx.Done():
				return
			case nextDur := <-c.topoReloadCh:
				if nextDur >= 5*time.Second {
					topoTicker.Reset(nextDur)
				}
			case <-topoTicker.C:
				snapSummary := hostinfo.CollectSummary()
				report := topology.CollectNodeSnapshot(creds.NodeID, snapSummary)
				if connCtx.Err() != nil {
					return
				}
				sendMu.Lock()
				var sendErr error
				if snapSummary.BMC != lastBMCState {
					sendErr = c.sendHostUpdate(stream, snapSummary)
					if sendErr == nil {
						lastBMCState = snapSummary.BMC
					}
				}
				if sendErr == nil {
					sendErr = c.writeTopologyReport(stream, report)
				}
				sendMu.Unlock()
				if sendErr != nil {
					select {
					case topoErrCh <- sendErr:
					default:
					}
					return
				}
			}
		}
	}()

	ticker := time.NewTicker(hbInterval)
	defer ticker.Stop()

	for {
		select {
		case <-connCtx.Done():
			return connCtx.Err()
		case nextHB := <-c.hbReloadCh:
			if nextHB >= 2*time.Second {
				ticker.Reset(nextHB)
			}
		case err := <-readErrCh:
			return fmt.Errorf("control stream closed: %w", err)
		case err := <-topoErrCh:
			return fmt.Errorf("send topology report: %w", err)
		case <-ticker.C:
			hb := c.collectHeartbeatPayload(creds.NodeID)
			sendMu.Lock()
			err := c.writeHeartbeat(stream, hb)
			sendMu.Unlock()
			if err != nil {
				return fmt.Errorf("send heartbeat: %w", err)
			}
		}
	}
}

func (c *Client) sendHostUpdate(w io.Writer, summary protocol.HostSummary) error {
	frame, err := protocol.NewFrame(protocol.FrameHostUpdate, c.seq.Add(1), summary)
	if err != nil {
		return err
	}
	return protocol.WriteFrame(w, frame)
}

func (c *Client) writeTopologyReport(w io.Writer, report protocol.NodeTopologyReport) error {
	frame, err := protocol.NewFrame(protocol.FrameTopologyReport, c.seq.Add(1), report)
	if err != nil {
		return err
	}
	return protocol.WriteFrame(w, frame)
}

func (c *Client) collectHeartbeatPayload(nodeID string) protocol.HeartbeatPayload {
	stats := hostinfo.CollectRuntimeStats()
	diskReadBps, diskWriteBps, diskIOPS := CollectDiskThroughputDelta()
	return protocol.HeartbeatPayload{
		NodeID:            nodeID,
		AgentVersion:      c.cfg.AgentVersion,
		TimestampUnix:     time.Now().UTC().Unix(),
		UptimeSec:         stats.UptimeSec,
		MemUsedBytes:      stats.MemUsedBytes,
		CPUUsagePct:       stats.CPUUsagePct,
		StorageTotalBytes: stats.StorageTotalBytes,
		StorageUsedBytes:  stats.StorageUsedBytes,
		StoragePartitions: stats.StoragePartitions,
		NetRxBps:          stats.NetRxBps,
		NetTxBps:          stats.NetTxBps,
		DiskReadBps:       diskReadBps,
		DiskWriteBps:      diskWriteBps,
		DiskIOPS:          diskIOPS,
		NetInterfaces:     stats.NetInterfaces,
		LatencyMs:         c.currentLatencyMs(),
		Load1:             stats.Load1,
		Load5:             stats.Load5,
		Load15:            stats.Load15,
	}
}

func (c *Client) writeHeartbeat(w io.Writer, hb protocol.HeartbeatPayload) error {
	seq := c.seq.Add(1)
	frame, err := protocol.NewFrame(protocol.FrameHeartbeat, seq, hb)
	if err != nil {
		return err
	}
	c.markHeartbeatSent(seq)
	return protocol.WriteFrame(w, frame)
}

func (c *Client) markHeartbeatSent(seq uint64) {
	now := time.Now()
	c.rttMu.Lock()
	if c.pendingHB == nil {
		c.pendingHB = make(map[uint64]time.Time)
	}
	for k, t := range c.pendingHB {
		if now.Sub(t) > time.Minute {
			delete(c.pendingHB, k)
		}
	}
	c.pendingHB[seq] = now
	c.rttMu.Unlock()
}

func (c *Client) recordHeartbeatAck(seq uint64) {
	now := time.Now()
	c.rttMu.Lock()
	if sentAt, ok := c.pendingHB[seq]; ok {
		delete(c.pendingHB, seq)
		ms := now.Sub(sentAt).Seconds() * 1000.0
		c.lastLatencyMs = math.Round(ms*100) / 100
	}
	c.rttMu.Unlock()
}

func (c *Client) currentLatencyMs() float64 {
	c.rttMu.Lock()
	defer c.rttMu.Unlock()
	return c.lastLatencyMs
}

func buildWSURL(masterURL, path string) (string, error) {
	u, err := url.Parse(masterURL)
	if err != nil {
		return "", fmt.Errorf("invalid master url: %w", err)
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("unsupported master url scheme %q", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + path
	return u.String(), nil
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
