// Command voiceprint-eval measures a local voiceprint provider without changing
// any household state. Its input is a human-reviewed manifest, never a NAS scan.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/identity"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/speech"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/store"
)

type sample struct {
	File     string `json:"file"`
	SHA256   string `json:"sha256"`
	Source   string `json:"source_group"`
	Member   string `json:"member_id"`
	Approved bool   `json:"approved"`
}

type trial struct {
	Wake    sample `json:"wake"`
	Command sample `json:"command"`
}

type manifest struct {
	Enrollment []sample `json:"enrollment"`
	Trials     []trial  `json:"trials"`
}

type tally struct {
	Total       int `json:"total"`
	Correct     int `json:"correct"`
	Rejected    int `json:"rejected"`
	WrongMember int `json:"wrong_member"`
}

type report struct {
	Model     string                 `json:"model_version"`
	Threshold float64                `json:"threshold"`
	Margin    float64                `json:"margin"`
	Known     map[domain.Role]*tally `json:"same_speaker"`
	Unknown   tally                  `json:"unknown"`
	Handoff   tally                  `json:"handoff"`
}

func main() {
	dir := flag.String("config-dir", "", "local hub configuration with the intended provider and roster")
	file := flag.String("manifest", "", "reviewed local JSON with enrollment and paired held-out samples")
	flag.Parse()
	if *dir == "" || *file == "" || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := evaluate(context.Background(), *dir, *file); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func evaluate(ctx context.Context, configDir, path string) error {
	cfg, err := config.LoadBundle(configDir)
	if err != nil {
		return err
	}
	v := cfg.Hub.Voiceprint
	if !v.Enabled {
		return errors.New("enable the intended voiceprint provider in the offline configuration")
	}
	var input manifest
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&input); err != nil {
		return err
	}
	if dec.Decode(new(any)) != io.EOF || len(input.Enrollment) == 0 || len(input.Trials) == 0 {
		return errors.New("expected one manifest with enrollment and trials")
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer root.Close()
	db, err := store.Open(":memory:")
	if err != nil {
		return err
	}
	defer db.Close()
	resolver := identity.NewStoreResolver(db, cfg.Members)
	provider := resolver.ConfigureVoiceprint(v)
	if err := resolver.SeedFromConfig(ctx); err != nil {
		return err
	}
	roles := map[string]domain.Role{}
	for _, m := range cfg.Members.Members {
		roles[m.MemberID] = m.Role
	}
	enrolled := map[string]bool{}
	groups := map[string]bool{}
	hashes := map[[32]byte]bool{}
	load := func(s sample, enroll bool) ([]byte, error) {
		if !s.Approved || strings.TrimSpace(s.Source) == "" || (s.Member == "" && enroll) || (s.Member != "" && !roles[s.Member].Valid()) {
			return nil, errors.New("expected approved audio, a source group and a valid member (empty only for unknown test voices)")
		}
		if !enroll && (groups[s.Source] || (s.Member != "" && !enrolled[s.Member])) {
			return nil, errors.New("test group overlaps enrollment or expected member has not been enrolled")
		}
		file, err := root.Open(s.File)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		const limit = 10 << 20
		raw, err := io.ReadAll(io.LimitReader(file, limit+1))
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(raw)
		if len(raw) > limit || !speech.IsWAV(raw) || hex.EncodeToString(sum[:]) != s.SHA256 {
			return nil, errors.New("expected a WAV up to 10 MiB with its reviewed SHA-256")
		}
		normalized, err := speech.NormalizeWAVTo16kMonoPCM16(raw)
		if err != nil {
			return nil, err
		}
		pcm, err := speech.StripWAVHeader(normalized)
		if err != nil {
			return nil, err
		}
		if len(bytes.Trim(pcm, "\x00")) == 0 {
			return nil, errors.New("silent sample")
		}
		key := sha256.Sum256(pcm)
		if hashes[key] {
			return nil, errors.New("repeated PCM would bias the comparison")
		}
		hashes[key] = true
		if enroll {
			groups[s.Source] = true
			enrolled[s.Member] = true
		}
		return pcm, nil
	}
	for i, s := range input.Enrollment {
		pcm, err := load(s, true)
		if err != nil {
			return fmt.Errorf("enrollment %d: %w", i+1, err)
		}
		if err := resolver.EnrollSample(ctx, s.Member, pcm); err != nil {
			return err
		}
	}
	out := report{Model: provider.ModelVersion(), Threshold: v.Threshold, Margin: v.Margin, Known: map[domain.Role]*tally{}}
	unsafe := false
	for i, t := range input.Trials {
		wake, err := load(t.Wake, false)
		if err != nil {
			return fmt.Errorf("trial %d wake: %w", i+1, err)
		}
		if len(wake) > 64000 {
			return fmt.Errorf("trial %d: trim the wake sample to at most two seconds", i+1)
		}
		command, err := load(t.Command, false)
		if err != nil {
			return fmt.Errorf("trial %d command: %w", i+1, err)
		}
		w := resolver.Resolve(ctx, identity.IdentityInput{AudioPCM16: wake})
		s := resolver.Resolve(ctx, identity.IdentityInput{AudioPCM16: command, Prior: &identity.VoicePrincipal{Kind: w.Kind, MemberID: w.MemberID}})
		var counts *tally
		expected := ""
		switch {
		case t.Wake.Member != t.Command.Member:
			counts = &out.Handoff
		case t.Command.Member == "":
			counts = &out.Unknown
		default:
			expected = t.Command.Member
			role := roles[expected]
			if out.Known[role] == nil {
				out.Known[role] = new(tally)
			}
			counts = out.Known[role]
		}
		counts.Total++
		if w.Source == "fallback" || s.Source == "fallback" {
			return fmt.Errorf("trial %d: no usable evidence; check the audio and provider", i+1)
		}
		if s.Kind != domain.IdentityIdentified {
			counts.Rejected++
		} else if s.MemberID == expected {
			counts.Correct++
		} else {
			counts.WrongMember++
			unsafe = true
		}
	}
	if err := json.NewEncoder(os.Stdout).Encode(out); err != nil {
		return err
	}
	if unsafe {
		return errors.New("incorrect identity accepted; do not activate")
	}
	for role, counts := range out.Known {
		if counts.Correct == 0 {
			return fmt.Errorf("no correct verification for role %s", role)
		}
	}
	if len(out.Known) == 0 || out.Unknown.Total == 0 || out.Handoff.Total == 0 {
		return errors.New("incomplete coverage: require known, unknown and speaker-change trials")
	}
	return nil
}
