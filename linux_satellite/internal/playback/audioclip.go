package playback

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	clipDrainPad        = 240 * time.Millisecond
	clipStartFetchGrace = 4 * time.Second
	clipAPITimeout      = 5 * time.Second
)

// SonosAudioClipConfig configures the local loopback WAV server + Sonos HTTPS AudioClip sink.
type SonosAudioClipConfig struct {
	InfoURL          string
	APIBaseURL       string
	APIKey           string
	AppID            string
	PlayerID         string
	StreamBindAddr   string
	StreamPublicHost string
	TTSGain          float64
	CueGain          float64
	Cues             map[string][]byte
}

// SonosAudioClipSink streams chunked WAV over a local loopback HTTP server and plays it
// through Sonos's native HTTPS :1443 AudioClip API (automatic music/HDMI ducking + fast DELETE cancel).
type SonosAudioClipSink struct {
	cfg        SonosAudioClipConfig
	httpClient *http.Client
	ln         net.Listener
	srv        *http.Server
	baseStream string

	mu       sync.Mutex
	playerID string
	streams  map[string]*clipStream
}

func NewSonosAudioClipSink(cfg SonosAudioClipConfig) (*SonosAudioClipSink, error) {
	if cfg.TTSGain <= 0 {
		cfg.TTSGain = 1.0
	}
	if cfg.CueGain <= 0 {
		cfg.CueGain = 1.0
	}
	ln, err := net.Listen("tcp", cfg.StreamBindAddr)
	if err != nil {
		return nil, fmt.Errorf("listen audio clip stream server on %q: %w", cfg.StreamBindAddr, err)
	}
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	host := cfg.StreamPublicHost
	if host == "" {
		host = "127.0.0.1"
	}

	s := &SonosAudioClipSink{
		cfg: cfg,
		httpClient: &http.Client{
			Timeout: clipAPITimeout,
			Transport: &http.Transport{
				// Sonos local :1443 serves a device-local self-signed TLS certificate on loopback.
				TLSClientConfig:     &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
				MaxIdleConnsPerHost: 4,
				IdleConnTimeout:     60 * time.Second,
			},
		},
		ln:         ln,
		baseStream: fmt.Sprintf("http://%s/clip", net.JoinHostPort(host, port)),
		playerID:   strings.TrimSpace(cfg.PlayerID),
		streams:    make(map[string]*clipStream),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /clip/{token}", s.handleServeClip)
	s.srv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		if err := s.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Warn("sonos audioclip loopback HTTP server exited", "error", err)
		}
	}()
	return s, nil
}

func (s *SonosAudioClipSink) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	s.mu.Lock()
	active := make([]*clipStream, 0, len(s.streams))
	for _, st := range s.streams {
		active = append(active, st)
	}
	s.mu.Unlock()
	for _, st := range active {
		_ = st.Cancel(ctx)
	}
	return s.srv.Shutdown(ctx)
}

func (s *SonosAudioClipSink) LocalCues() []string {
	keys := make([]string, 0, len(s.cfg.Cues))
	for k := range s.cfg.Cues {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func (s *SonosAudioClipSink) CuePCM(name string) ([]byte, bool) {
	p, ok := s.cfg.Cues[name]
	return p, ok
}

func (s *SonosAudioClipSink) resolvePlayerID(ctx context.Context) (string, error) {
	s.mu.Lock()
	id := s.playerID
	s.mu.Unlock()
	if id != "" {
		return id, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.cfg.InfoURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch sonos info %q: %w", s.cfg.InfoURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("sonos info returned HTTP %d", resp.StatusCode)
	}
	var payload struct {
		PlayerID string `json:"playerId"`
		Device   struct {
			ID string `json:"id"`
		} `json:"device"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return "", fmt.Errorf("decode sonos info: %w", err)
	}
	id = strings.TrimSpace(payload.PlayerID)
	if id == "" {
		id = strings.TrimSpace(payload.Device.ID)
	}
	if id == "" {
		return "", errors.New("sonos info missing playerId")
	}
	s.mu.Lock()
	s.playerID = id
	s.mu.Unlock()
	return id, nil
}

func (s *SonosAudioClipSink) Duck(ctx context.Context) error {
	return s.postPlayerVolumeAction(ctx, "duck")
}

func (s *SonosAudioClipSink) Unduck(ctx context.Context) error {
	return s.postPlayerVolumeAction(ctx, "unduck")
}

func (s *SonosAudioClipSink) postPlayerVolumeAction(ctx context.Context, action string) error {
	playerID, err := s.resolvePlayerID(ctx)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/players/%s/playerVolume/%s", strings.TrimRight(s.cfg.APIBaseURL, "/"), playerID, action)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader([]byte("{}")))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Sonos-Api-Key", s.cfg.APIKey)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("sonos playerVolume/%s returned HTTP %d", action, resp.StatusCode)
	}
	return nil
}

func (s *SonosAudioClipSink) PlayCue(ctx context.Context, name, priority string, volumePct int) error {
	pcm, ok := s.cfg.Cues[name]
	if !ok || len(pcm) == 0 {
		return fmt.Errorf("unknown local cue %q", name)
	}
	gain := s.cfg.CueGain
	if volumePct > 0 && volumePct < 100 {
		gain *= float64(volumePct) / 100.0
	}
	scaled := ScalePCM16(nil, pcm, gain)
	st, err := s.startClip(ctx, priority, WrapFixedWAV(scaled), len(scaled), 1.0)
	if err != nil {
		return err
	}
	return st.Finish(ctx)
}

func (s *SonosAudioClipSink) StartStream(ctx context.Context, priority string, volumePct int) (Stream, error) {
	gain := s.cfg.TTSGain
	if volumePct > 0 && volumePct < 100 {
		gain *= float64(volumePct) / 100.0
	}
	return s.startClip(ctx, priority, nil, 0, gain)
}

func (s *SonosAudioClipSink) startClip(ctx context.Context, priority string, fixedWAV []byte, fixedPCMBytes int, gain float64) (*clipStream, error) {
	playerID, err := s.resolvePlayerID(ctx)
	if err != nil {
		return nil, err
	}
	var rnd [12]byte
	_, _ = rand.Read(rnd[:])
	token := hex.EncodeToString(rnd[:]) + ".wav"

	st := &clipStream{
		sink:         s,
		token:        token,
		playerID:     playerID,
		gain:         gain,
		fixedWAV:     fixedWAV,
		chunks:       make(chan []byte, 64),
		startedCh:    make(chan struct{}),
		servedDoneCh: make(chan struct{}),
		cancelCh:     make(chan struct{}),
		eofCh:        make(chan struct{}),
	}
	if fixedWAV != nil {
		st.totalPCMBytes = fixedPCMBytes
	}

	s.mu.Lock()
	s.streams[token] = st
	s.mu.Unlock()

	body := map[string]any{
		"name":      "family-agent",
		"appId":     s.cfg.AppID,
		"clipType":  "CUSTOM",
		"priority":  priority,
		"streamUrl": s.baseStream + "/" + token,
	}
	encoded, _ := json.Marshal(body)
	endpoint := fmt.Sprintf("%s/players/%s/audioClip", strings.TrimRight(s.cfg.APIBaseURL, "/"), playerID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		s.unregisterStream(token)
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Sonos-Api-Key", s.cfg.APIKey)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		s.unregisterStream(token)
		return nil, fmt.Errorf("POST audioClip: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		s.unregisterStream(token)
		return nil, fmt.Errorf("POST audioClip returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	var clipResp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(respBytes, &clipResp); err == nil && clipResp.ID != "" {
		st.mu.Lock()
		st.clipID = clipResp.ID
		st.mu.Unlock()
	}
	return st, nil
}

func (s *SonosAudioClipSink) unregisterStream(token string) {
	s.mu.Lock()
	delete(s.streams, token)
	s.mu.Unlock()
}

func (s *SonosAudioClipSink) deleteClip(ctx context.Context, playerID, clipID string) error {
	if playerID == "" || clipID == "" {
		return nil
	}
	endpoint := fmt.Sprintf("%s/players/%s/audioClip/%s", strings.TrimRight(s.cfg.APIBaseURL, "/"), playerID, clipID)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Sonos-Api-Key", s.cfg.APIKey)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

func (s *SonosAudioClipSink) handleServeClip(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	s.mu.Lock()
	st := s.streams[token]
	s.mu.Unlock()
	if st == nil {
		http.NotFound(w, r)
		return
	}
	defer func() {
		st.markServedDone()
		s.unregisterStream(token)
	}()

	st.markStarted()
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Cache-Control", "no-store")
	flusher, _ := w.(http.Flusher)

	if st.fixedWAV != nil {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(st.fixedWAV)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(st.fixedWAV)
		if flusher != nil {
			flusher.Flush()
		}
		return
	}

	// Chunked WAV streaming: omit Content-Length and flush the 44-byte streaming header immediately.
	w.WriteHeader(http.StatusOK)
	hdr := StreamingWAVHeader(SampleRate, Channels, BitsPerSample)
	if _, err := w.Write(hdr[:]); err != nil {
		return
	}
	if flusher != nil {
		flusher.Flush()
	}

	for {
		select {
		case <-r.Context().Done():
			return
		case <-st.cancelCh:
			return
		case chunk := <-st.chunks:
			if _, err := w.Write(chunk); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		case <-st.eofCh:
			for {
				select {
				case <-r.Context().Done():
					return
				case <-st.cancelCh:
					return
				case chunk := <-st.chunks:
					if _, err := w.Write(chunk); err != nil {
						return
					}
					if flusher != nil {
						flusher.Flush()
					}
				default:
					return
				}
			}
		}
	}
}

type clipStream struct {
	sink     *SonosAudioClipSink
	token    string
	playerID string
	gain     float64
	fixedWAV []byte

	chunks chan []byte

	startOnce    sync.Once
	startedCh    chan struct{}
	servedOnce   sync.Once
	servedDoneCh chan struct{}
	cancelOnce   sync.Once
	cancelCh     chan struct{}
	eofOnce      sync.Once
	eofCh        chan struct{}

	mu            sync.Mutex
	clipID        string
	startedAt     time.Time
	totalPCMBytes int
	cancelled     bool
}

func (c *clipStream) markStarted() {
	c.startOnce.Do(func() {
		c.mu.Lock()
		c.startedAt = time.Now()
		c.mu.Unlock()
		close(c.startedCh)
	})
}

func (c *clipStream) markServedDone() {
	c.servedOnce.Do(func() {
		close(c.servedDoneCh)
	})
}

func (c *clipStream) WritePCM16(pcm []byte) error {
	if len(pcm) == 0 {
		return nil
	}
	c.mu.Lock()
	if c.cancelled {
		c.mu.Unlock()
		return context.Canceled
	}
	scaled := ScalePCM16(nil, pcm, c.gain)
	c.totalPCMBytes += len(scaled)
	c.mu.Unlock()

	select {
	case c.chunks <- scaled:
		return nil
	case <-c.cancelCh:
		return context.Canceled
	case <-c.eofCh:
		return errors.New("clip stream already finished")
	}
}

func (c *clipStream) Finish(ctx context.Context) error {
	c.eofOnce.Do(func() { close(c.eofCh) })

	// Wait for anacapad to fetch and finish consuming the HTTP stream.
	fetchTimer := time.NewTimer(clipStartFetchGrace)
	select {
	case <-c.startedCh:
		fetchTimer.Stop()
	case <-c.cancelCh:
		fetchTimer.Stop()
		return context.Canceled
	case <-ctx.Done():
		fetchTimer.Stop()
		return ctx.Err()
	case <-fetchTimer.C:
		c.sink.unregisterStream(c.token)
		return errors.New("timed out waiting for Sonos to fetch AudioClip stream")
	}

	select {
	case <-c.servedDoneCh:
	case <-c.cancelCh:
		return context.Canceled
	case <-ctx.Done():
		return ctx.Err()
	}

	// Wait for remaining speaker buffer playback duration so follow-up capture does not clip the tail.
	c.mu.Lock()
	started := c.startedAt
	pcmBytes := c.totalPCMBytes
	c.mu.Unlock()

	audioDur := time.Duration(pcmBytes) * time.Second / BytesPerSec
	elapsed := time.Since(started)
	wait := audioDur - elapsed + clipDrainPad
	if wait < clipDrainPad {
		wait = clipDrainPad
	}
	drainTimer := time.NewTimer(wait)
	defer drainTimer.Stop()
	select {
	case <-drainTimer.C:
		return nil
	case <-c.cancelCh:
		return context.Canceled
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *clipStream) Cancel(ctx context.Context) error {
	c.mu.Lock()
	c.cancelled = true
	clipID := c.clipID
	c.mu.Unlock()

	c.cancelOnce.Do(func() { close(c.cancelCh) })
	c.sink.unregisterStream(c.token)

	delCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return c.sink.deleteClip(delCtx, c.playerID, clipID)
}
