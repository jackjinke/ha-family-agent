package nodelink

import (
	"bytes"
	"cmp"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"golang.org/x/crypto/ssh"
)

const (
	defaultBootstrapPort         = 22
	defaultBootstrapUser         = "root"
	defaultBootstrapCommand      = "bootstrap"
	defaultBootstrapOfflineGrace = 20 * time.Second
	defaultBootstrapMinRetry     = 30 * time.Second
	defaultBootstrapMaxRetry     = 300 * time.Second
	defaultBootstrapDialTimeout  = 8 * time.Second
	defaultBootstrapRunTimeout   = 15 * time.Second
)

type bootstrapTarget struct {
	nodeID        string
	host          string
	port          int
	user          string
	keyFile       string
	hostKeySHA256 string
	command       string
	offlineGrace  time.Duration
	minRetry      time.Duration
	maxRetry      time.Duration
}

// Bootstrapper monitors configured Linux satellites on a nodelink Server and
// triggers a restricted SSH command whenever a target remains disconnected.
type Bootstrapper struct {
	server      *Server
	targets     []bootstrapTarget
	dialTimeout time.Duration
	runTimeout  time.Duration
}

// NewBootstrapper returns nil when no nodes define bootstrap.ssh_host.
func NewBootstrapper(server *Server, nodes []config.NodeConfig) *Bootstrapper {
	if server == nil {
		return nil
	}
	var targets []bootstrapTarget
	for _, n := range nodes {
		if n.Bootstrap == nil || strings.TrimSpace(n.Bootstrap.SSHHost) == "" {
			continue
		}
		b := n.Bootstrap
		grace := defaultBootstrapOfflineGrace
		if b.OfflineGraceSeconds > 0 {
			grace = time.Duration(b.OfflineGraceSeconds) * time.Second
		}
		minRetry := defaultBootstrapMinRetry
		if b.MinRetrySeconds > 0 {
			minRetry = time.Duration(b.MinRetrySeconds) * time.Second
		}
		maxRetry := defaultBootstrapMaxRetry
		if b.MaxRetrySeconds > 0 {
			maxRetry = time.Duration(b.MaxRetrySeconds) * time.Second
		}
		if maxRetry < minRetry {
			maxRetry = minRetry
		}
		targets = append(targets, bootstrapTarget{
			nodeID:        n.NodeID,
			host:          strings.TrimSpace(b.SSHHost),
			port:          cmp.Or(b.SSHPort, defaultBootstrapPort),
			user:          cmp.Or(strings.TrimSpace(b.SSHUser), defaultBootstrapUser),
			keyFile:       strings.TrimSpace(b.SSHKeyFile),
			hostKeySHA256: strings.TrimSpace(b.SSHHostKeySHA256),
			command:       cmp.Or(strings.TrimSpace(b.Command), defaultBootstrapCommand),
			offlineGrace:  grace,
			minRetry:      minRetry,
			maxRetry:      maxRetry,
		})
	}
	if len(targets) == 0 {
		return nil
	}
	return &Bootstrapper{
		server:      server,
		targets:     targets,
		dialTimeout: defaultBootstrapDialTimeout,
		runTimeout:  defaultBootstrapRunTimeout,
	}
}

// SetTimeouts overrides internal durations (intended for deterministic E2E tests).
func (b *Bootstrapper) SetTimeouts(offlineGrace, minRetry, maxRetry, dialTimeout, runTimeout time.Duration) {
	if dialTimeout > 0 {
		b.dialTimeout = dialTimeout
	}
	if runTimeout > 0 {
		b.runTimeout = runTimeout
	}
	for i := range b.targets {
		if offlineGrace > 0 {
			b.targets[i].offlineGrace = offlineGrace
		}
		if minRetry > 0 {
			b.targets[i].minRetry = minRetry
		}
		if maxRetry > 0 {
			b.targets[i].maxRetry = maxRetry
		}
	}
}

// Run blocks until ctx is cancelled, maintaining one independent monitor loop per target.
func (b *Bootstrapper) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, target := range b.targets {
		wg.Add(1)
		go func(t bootstrapTarget) {
			defer wg.Done()
			b.monitorTarget(ctx, t)
		}(target)
	}
	wg.Wait()
}

func (b *Bootstrapper) monitorTarget(ctx context.Context, t bootstrapTarget) {
	changes, unsub := b.server.SubscribeConnChanges(t.nodeID)
	defer unsub()

	backoff := t.minRetry
	for {
		if ctx.Err() != nil {
			return
		}
		if b.server.IsConnected(t.nodeID) {
			backoff = t.minRetry
			select {
			case <-ctx.Done():
				return
			case <-changes:
				continue
			}
		}

		// Wait offlineGrace before first trigger so brief reconnects do not re-launch.
		if !sleepOrNotify(ctx, t.offlineGrace, changes) {
			return
		}
		if b.server.IsConnected(t.nodeID) {
			backoff = t.minRetry
			continue
		}

		if err := b.triggerOnce(ctx, t); err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.WarnContext(ctx, "nodelink ssh bootstrap failed",
				"node_id", t.nodeID, "host", t.host, "port", t.port,
				"next_retry", backoff.String(), "error", err)
		} else {
			slog.InfoContext(ctx, "nodelink ssh bootstrap triggered",
				"node_id", t.nodeID, "host", t.host, "port", t.port)
		}

		// Wait backoff (waking immediately if the node connects on nodelink).
		if !sleepOrNotify(ctx, backoff, changes) {
			return
		}
		if b.server.IsConnected(t.nodeID) {
			backoff = t.minRetry
			continue
		}
		backoff = min(backoff*2, t.maxRetry)
	}
}

func sleepOrNotify(ctx context.Context, d time.Duration, notify <-chan struct{}) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-notify:
		return true
	case <-timer.C:
		return true
	}
}

func (b *Bootstrapper) triggerOnce(ctx context.Context, t bootstrapTarget) error {
	keyPEM, err := os.ReadFile(t.keyFile)
	if err != nil {
		return fmt.Errorf("read ssh key: %w", err)
	}
	signer, err := ssh.ParsePrivateKey(keyPEM)
	if err != nil {
		return fmt.Errorf("parse ssh key: %w", err)
	}

	addr := net.JoinHostPort(t.host, strconv.Itoa(t.port))
	dialCtx, cancelDial := context.WithTimeout(ctx, b.dialTimeout)
	defer cancelDial()

	var dialer net.Dialer
	rawConn, err := dialer.DialContext(dialCtx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("dial %s: %w", addr, err)
	}
	defer func() { _ = rawConn.Close() }()

	// Bound the SSH handshake and command execution against stalled peers.
	deadline := time.Now().Add(b.dialTimeout + b.runTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = rawConn.SetDeadline(deadline)

	sshCfg := &ssh.ClientConfig{
		User: t.user,
		Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			got := ssh.FingerprintSHA256(key)
			if subtle.ConstantTimeCompare([]byte(got), []byte(t.hostKeySHA256)) != 1 {
				return fmt.Errorf("ssh host key mismatch: got %s", got)
			}
			return nil
		},
		Timeout: b.dialTimeout,
	}

	c, chans, reqs, err := ssh.NewClientConn(rawConn, addr, sshCfg)
	if err != nil {
		return fmt.Errorf("ssh handshake: %w", err)
	}
	client := ssh.NewClient(c, chans, reqs)
	defer func() { _ = client.Close() }()

	session, err := client.NewSession()
	if err != nil {
		return fmt.Errorf("open ssh session: %w", err)
	}
	defer func() { _ = session.Close() }()

	var stderr bytes.Buffer
	session.Stderr = &stderr
	runCtx, cancelRun := context.WithTimeout(ctx, b.runTimeout)
	defer cancelRun()

	done := make(chan error, 1)
	go func() {
		done <- session.Run(t.command)
	}()

	select {
	case err := <-done:
		if err != nil {
			msg := strings.TrimSpace(stderr.String())
			if len(msg) > 200 {
				msg = msg[:200]
			}
			if msg != "" {
				return fmt.Errorf("run command: %w (%s)", err, msg)
			}
			return fmt.Errorf("run command: %w", err)
		}
		return nil
	case <-runCtx.Done():
		_ = client.Close()
		return errors.New("bootstrap command timed out")
	}
}
