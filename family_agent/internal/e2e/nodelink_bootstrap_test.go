package e2e

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/node"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/transport/nodelink"
	"golang.org/x/crypto/ssh"
)

func generateECDSAPEM(t *testing.T) ([]byte, ssh.Signer) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	der, err := x509.MarshalECPrivateKey(priv)
	must(t, err)
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
	signer, err := ssh.NewSignerFromKey(priv)
	must(t, err)
	return pemBytes, signer
}

func startFakeSSHServer(t *testing.T, hostSigner ssh.Signer, wantPub ssh.PublicKey, onExec func(cmd string)) (string, int) {
	t.Helper()
	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if conn.User() == "root" && string(key.Marshal()) == string(wantPub.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, os.ErrPermission
		},
	}
	srvCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				_, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for chReq := range chans {
					if chReq.ChannelType() != "session" {
						_ = chReq.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					ch, chReqs, err := chReq.Accept()
					if err != nil {
						continue
					}
					go func() {
						defer func() { _ = ch.Close() }()
						for req := range chReqs {
							if req.Type == "exec" {
								var cmd string
								if len(req.Payload) >= 4 {
									n := binary.BigEndian.Uint32(req.Payload[:4])
									if int(4+n) <= len(req.Payload) {
										cmd = string(req.Payload[4 : 4+n])
									}
								}
								if onExec != nil {
									onExec(cmd)
								}
								_ = req.Reply(true, nil)
								var exitZero [4]byte
								_, _ = ch.SendRequest("exit-status", false, exitZero[:])
								return
							}
							_ = req.Reply(false, nil)
						}
					}()
				}
			}(conn)
		}
	}()

	tcpAddr := ln.Addr().(*net.TCPAddr)
	return tcpAddr.IP.String(), tcpAddr.Port
}

func TestNodelinkSSHBootstrapLifecycleAndHostKeyPinning(t *testing.T) {
	_, hostSigner := generateECDSAPEM(t)
	clientKeyPEM, clientSigner := generateECDSAPEM(t)
	keyFile := filepath.Join(t.TempDir(), "boot.key")
	must(t, os.WriteFile(keyFile, clientKeyPEM, 0o600))

	execCh := make(chan string, 8)
	var execCount atomic.Int32
	host, port := startFakeSSHServer(t, hostSigner, clientSigner.PublicKey(), func(cmd string) {
		execCount.Add(1)
		execCh <- cmd
	})

	nodesCfg := config.NodesConfig{
		AcousticGroups: []config.AcousticGroupConfig{{GroupID: "g1", ElectionWindowMS: 150, CooldownMS: 500, LeaseTTLSeconds: 30}},
		Nodes: []config.NodeConfig{{
			NodeID:          "sat-linux-1",
			RoomID:          "living_room",
			HAAreaID:        "living_room",
			AcousticGroupID: "g1",
			PrivacyLevel:    domain.PrivacyPublic,
			Bootstrap: &config.BootstrapConfig{
				SSHHost:          host,
				SSHPort:          port,
				SSHUser:          "root",
				SSHKeyFile:       keyFile,
				SSHHostKeySHA256: ssh.FingerprintSHA256(hostSigner.PublicKey()),
				Command:          "ensure-satellite",
			},
		}},
	}
	nodeMgr := node.NewHubManager(nil, nil, nodesCfg, time.UTC)
	nl := nodelink.NewServer(nodelink.Deps{
		Nodes:      nodeMgr,
		NodeTokens: map[string]string{"sat-linux-1": "tok-1"},
	})
	ts := httptest.NewServer(nl.Handler())
	defer ts.Close()

	// 1. Mismatched host key fingerprint must fail closed and never execute the command.
	badCfg := nodesCfg.Nodes[0]
	badCopy := *badCfg.Bootstrap
	badCopy.SSHHostKeySHA256 = "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	badCfg.Bootstrap = &badCopy
	badBS := nodelink.NewBootstrapper(nl, []config.NodeConfig{badCfg})
	badBS.SetTimeouts(15*time.Millisecond, 30*time.Millisecond, 60*time.Millisecond, time.Second, time.Second)
	badCtx, cancelBad := context.WithTimeout(context.Background(), 120*time.Millisecond)
	badBS.Run(badCtx)
	cancelBad()
	if got := execCount.Load(); got != 0 {
		t.Fatalf("expected 0 executions on host key mismatch, got %d", got)
	}

	// 2. Matching pinned host key triggers when offline and stops once connected.
	bs := nodelink.NewBootstrapper(nl, nodesCfg.Nodes)
	bs.SetTimeouts(25*time.Millisecond, 60*time.Millisecond, 120*time.Millisecond, time.Second, time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		bs.Run(ctx)
		close(done)
	}()

	select {
	case cmd := <-execCh:
		if cmd != "ensure-satellite" {
			t.Fatalf("unexpected bootstrap command: %q", cmd)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial SSH bootstrap trigger")
	}

	// Simulate satellite connecting on nodelink: bootstrapper must pause while connected.
	ws, _, err := dialDirectWS(t, ts.URL, "sat-linux-1", "tok-1")
	must(t, err)
	time.Sleep(150 * time.Millisecond)
	countWhileOnline := execCount.Load()
	time.Sleep(150 * time.Millisecond)
	if execCount.Load() != countWhileOnline {
		t.Fatalf("bootstrapper fired while node was online (%d -> %d)", countWhileOnline, execCount.Load())
	}

	// Simulate Beam reboot / WS drop: bootstrapper must automatically re-trigger.
	_ = ws.Close()
	select {
	case cmd := <-execCh:
		if cmd != "ensure-satellite" {
			t.Fatalf("unexpected reconnect bootstrap command: %q", cmd)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for post-disconnect SSH bootstrap trigger")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("bootstrapper did not stop on context cancellation")
	}
}
