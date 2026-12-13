package desktop

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/fsx"
)

// ProfileID is the stable identity of the harness-owned Claude Desktop gateway profile.
const ProfileID = "bb5e4ae0-46be-4e48-8f41-99846211e9d5"

// ClientToken names the proxy client token minted by Desktop's credential helper.
const ClientToken = "desktop"

const (
	gatewayStateName = ".claude-code-desktop-state.json"
	legacyEntriesKey = "profiles"
)

// Model is a static gateway model exposed to Claude Desktop.
type Model struct {
	Name          string `json:"name"`
	LabelOverride string `json:"labelOverride"`
}

// GatewayOptions controls Claude Desktop's loopback gateway profile and its reversible activation.
type GatewayOptions struct {
	Root, BaseURL, Profile, HelperPath string
	HelperArgs                         []string
	Models                             []Model
	Headers                            map[string]string
	Revert, DryRun                     bool
}

type gatewayProfile struct {
	InferenceProvider               string            `json:"inferenceProvider"`
	InferenceGatewayBaseURL         string            `json:"inferenceGatewayBaseUrl"`
	InferenceGatewayAuthScheme      string            `json:"inferenceGatewayAuthScheme"`
	InferenceCredentialKind         string            `json:"inferenceCredentialKind"`
	InferenceCredentialHelper       string            `json:"inferenceCredentialHelper"`
	InferenceCredentialHelperTO     int               `json:"inferenceCredentialHelperTimeoutSec"`
	InferenceCredentialHelperArgs   []string          `json:"inferenceCredentialHelperArgs"`
	InferenceCredentialHelperTTL    int               `json:"inferenceCredentialHelperTtlSec"`
	InferenceCredentialHelperSilent bool              `json:"inferenceCredentialHelperSilentRefreshEnabled"`
	ModelDiscoveryEnabled           bool              `json:"modelDiscoveryEnabled"`
	InferenceModels                 []Model           `json:"inferenceModels"`
	InferenceCustomHeaders          map[string]string `json:"inferenceCustomHeaders,omitempty"`
}

type gatewayState struct {
	Schema              int             `json:"schema"`
	ProfileID           string          `json:"profileId"`
	PreviousPresent     bool            `json:"previousPresent"`
	PreviousAppliedID   json.RawMessage `json:"previousAppliedId"`
	PreviousModePresent bool            `json:"previousModePresent,omitempty"`
	PreviousMode        json.RawMessage `json:"previousMode,omitempty"`
}

type gatewayLayout struct{ profile, meta, state, cfg string }

type gatewayChange struct {
	path   string
	data   []byte
	remove bool
}

// GatewayRoot returns Claude Desktop's 3P gateway config directory for this OS.
func GatewayRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("desktop: resolve home directory: %w", err)
	}
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "Claude-3p"), nil
	case "linux":
		return filepath.Join(home, ".config", "Claude-3p"), nil
	case "windows":
		local := os.Getenv("LOCALAPPDATA")
		if local == "" {
			return "", errors.New("desktop: LOCALAPPDATA is unset")
		}
		return filepath.Join(local, "Claude-3p"), nil
	default:
		return "", fmt.Errorf("desktop: unsupported platform %s", runtime.GOOS)
	}
}

// HelperSpec returns the absolute helper command and args Desktop invokes to mint a short-lived proxy token.
func HelperSpec(profile string) (string, []string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", nil, fmt.Errorf("desktop: resolve executable: %w", err)
	}
	if !filepath.IsAbs(exe) {
		return "", nil, errors.New("desktop: helper executable must be absolute")
	}
	tail := []string{"gateway", "proxy", "--client-token", ClientToken, "--secret"}
	if profile != "" {
		tail = []string{"gateway", "proxy", "--client-token", ClientToken, "--profile", profile, "--secret"}
	}
	config := os.Getenv("CLAUDE_CONFIG_DIR")
	if config != "" {
		abs, err := filepath.Abs(config)
		if err != nil {
			return "", nil, err
		}
		if runtime.GOOS == "windows" {
			return "", nil, errors.New("desktop: helper cannot pass CLAUDE_CONFIG_DIR on Windows; unset it")
		}
		return "/usr/bin/env", append([]string{"CLAUDE_CONFIG_DIR=" + abs, exe}, tail...), nil
	}
	return exe, tail, nil
}

// ConfigureGateway transactionally writes or reverts Claude Desktop's loopback gateway profile.
func ConfigureGateway(opts GatewayOptions, w io.Writer) error {
	if w == nil {
		w = io.Discard
	}
	var err error
	if opts.Root == "" {
		if opts.Root, err = GatewayRoot(); err != nil {
			return err
		}
	}
	if opts.Root, err = filepath.Abs(opts.Root); err != nil {
		return err
	}
	if info, err := os.Stat(opts.Root); err != nil || !info.IsDir() {
		return fmt.Errorf("desktop: root %s is unavailable; open Claude Desktop first", opts.Root)
	}
	if !opts.Revert && opts.HelperPath == "" {
		if opts.HelperPath, opts.HelperArgs, err = HelperSpec(opts.Profile); err != nil {
			return err
		}
	}
	transactions.Lock()
	defer transactions.Unlock()
	return configureGatewayLocked(opts, w)
}

func configureGatewayLocked(opts GatewayOptions, w io.Writer) error {
	library := filepath.Join(opts.Root, "configLibrary")
	if err := checkGatewayLibrary(library); err != nil {
		return err
	}
	lay := gatewayLayout{
		profile: filepath.Join(library, ProfileID+".json"),
		meta:    filepath.Join(library, "_meta.json"),
		state:   filepath.Join(opts.Root, gatewayStateName),
		cfg:     filepath.Join(opts.Root, "claude_desktop_config.json"),
	}
	snaps, meta, entries, state, err := loadGatewayCurrent(lay)
	if err != nil {
		return err
	}
	filtered := withoutOurGatewayProfile(entries)
	changes, noop, err := buildGatewayChanges(opts, lay, snaps, meta, entries, filtered, state, w)
	if err != nil || noop {
		return err
	}
	if err := previewGatewayChanges(w, changes, opts.Headers); err != nil {
		return err
	}
	if opts.DryRun {
		return nil
	}
	return transactGateway(changes, snaps, library)
}

func buildGatewayChanges(
	opts GatewayOptions,
	lay gatewayLayout,
	snaps map[string]snapshot,
	meta map[string]json.RawMessage,
	entries, filtered []json.RawMessage,
	state gatewayState,
	w io.Writer,
) ([]gatewayChange, bool, error) {
	hasState := snaps[lay.state].exists
	if opts.Revert {
		has3p := snaps[lay.cfg].exists && cfgHas3pMode(snaps[lay.cfg].data)
		if !hasState && !snaps[lay.profile].exists && len(filtered) == len(entries) && !appliedIsOurs(meta["appliedId"]) && !has3p {
			_, err := fmt.Fprintln(w, "Desktop profile is not configured; nothing to revert")
			return nil, true, err
		}
		return revertGatewayChanges(meta, state, filtered, snaps, lay), false, nil
	}
	if !hasState && appliedIsOurs(meta["appliedId"]) {
		return nil, false, errors.New("desktop: profile is applied without saved revert state; run configure desktop --revert first")
	}
	if err := validateGatewayOptions(&opts); err != nil {
		return nil, false, err
	}
	return applyGatewayChanges(opts, meta, hasState, filtered, snaps, lay), false, nil
}

func checkGatewayLibrary(library string) error {
	fi, err := os.Lstat(library)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return errors.New("desktop: configLibrary is not a regular directory")
	}
	return nil
}

func loadGatewayCurrent(lay gatewayLayout) (map[string]snapshot, map[string]json.RawMessage, []json.RawMessage, gatewayState, error) {
	paths := []string{lay.profile, lay.meta, lay.meta + ".bak", lay.meta + ".revert.bak", lay.state, lay.cfg}
	snaps := make(map[string]snapshot, len(paths))
	for _, p := range paths {
		s, err := captureRegular(p)
		if err != nil {
			return nil, nil, nil, gatewayState{}, err
		}
		snaps[p] = s
	}
	meta := map[string]json.RawMessage{}
	if snaps[lay.meta].exists {
		var err error
		if meta, err = object(snaps[lay.meta].data); err != nil {
			return nil, nil, nil, gatewayState{}, fmt.Errorf("desktop: invalid _meta.json: %w", err)
		}
	}
	entries, err := gatewayEntries(meta)
	if err != nil {
		return nil, nil, nil, gatewayState{}, err
	}
	state, err := loadGatewayState(snaps[lay.state])
	if err != nil {
		return nil, nil, nil, gatewayState{}, err
	}
	return snaps, meta, entries, state, nil
}

func captureRegular(p string) (snapshot, error) {
	fi, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return snapshot{}, nil
	}
	if err != nil {
		return snapshot{}, err
	}
	if !fi.Mode().IsRegular() {
		return snapshot{}, fmt.Errorf("desktop: refusing non-regular file %s", p)
	}
	b, err := os.ReadFile(p)
	return snapshot{data: b, mode: fi.Mode().Perm(), exists: true}, err
}

func gatewayEntries(meta map[string]json.RawMessage) ([]json.RawMessage, error) {
	if id, ok := meta["appliedId"]; ok && !validAppliedID(id) {
		return nil, errors.New("desktop: invalid appliedId")
	}
	var entries []json.RawMessage
	for _, key := range []string{"entries", legacyEntriesKey} {
		raw, ok := meta[key]
		if !ok {
			continue
		}
		var list []json.RawMessage
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &list) != nil {
			return nil, fmt.Errorf("desktop: invalid %s array", key)
		}
		entries = append(entries, list...)
	}
	return entries, nil
}

func validAppliedID(raw json.RawMessage) bool {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return true
	}
	var s string
	return json.Unmarshal(raw, &s) == nil
}

func appliedIsOurs(raw json.RawMessage) bool {
	var id string
	return len(raw) > 0 && json.Unmarshal(raw, &id) == nil && id == ProfileID
}

func loadGatewayState(snap snapshot) (gatewayState, error) {
	var state gatewayState
	if !snap.exists {
		return state, nil
	}
	dec := json.NewDecoder(bytes.NewReader(snap.data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&state); err != nil {
		return state, fmt.Errorf("desktop: invalid revert state: %w", err)
	}
	if state.Schema != 1 || state.ProfileID != ProfileID || !validAppliedID(state.PreviousAppliedID) {
		return state, errors.New("desktop: invalid revert state fields")
	}
	return state, nil
}

func withoutOurGatewayProfile(entries []json.RawMessage) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(entries)+1)
	for _, entry := range entries {
		var row struct{ ID string }
		if json.Unmarshal(entry, &row) == nil && row.ID == ProfileID {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func applyGatewayChanges(
	opts GatewayOptions,
	meta map[string]json.RawMessage,
	hasState bool,
	filtered []json.RawMessage,
	snaps map[string]snapshot,
	lay gatewayLayout,
) []gatewayChange {
	var changes []gatewayChange
	if !hasState {
		prev, present := meta["appliedId"]
		if !present {
			prev = json.RawMessage("null")
		}
		prevMode, modePresent := readDeploymentModeRaw(snaps[lay.cfg])
		st := gatewayState{
			Schema: 1, ProfileID: ProfileID, PreviousPresent: present, PreviousAppliedID: prev,
			PreviousModePresent: modePresent, PreviousMode: prevMode,
		}
		changes = append(changes, gatewayChange{path: lay.state, data: marshalIndented(st)})
	}
	// Desktop opens in 3p only when the persisted mode says so; revert puts back the value saved in state.
	if c, ok := deploymentModeChange(snaps[lay.cfg], lay.cfg, json.RawMessage(`"3p"`)); ok {
		changes = append(changes, c)
	}
	if m := snaps[lay.meta]; m.exists && !snaps[lay.meta+".bak"].exists {
		changes = append(changes, gatewayChange{path: lay.meta + ".bak", data: m.data})
	}
	filtered = append(filtered, marshalCompact(map[string]string{"id": ProfileID, "name": opts.Profile}))
	delete(meta, legacyEntriesKey)
	meta["entries"] = marshalCompact(filtered)
	meta["appliedId"] = marshalCompact(ProfileID)
	p := gatewayProfile{
		InferenceProvider: "gateway", InferenceGatewayBaseURL: opts.BaseURL,
		InferenceGatewayAuthScheme: "bearer", InferenceCredentialKind: "helper-script",
		InferenceCredentialHelper: opts.HelperPath, InferenceCredentialHelperArgs: opts.HelperArgs,
		InferenceCredentialHelperTTL: 900, InferenceCredentialHelperTO: 300,
		InferenceCredentialHelperSilent: true,
		InferenceModels:                 opts.Models, InferenceCustomHeaders: opts.Headers,
	}
	return append(changes,
		gatewayChange{path: lay.profile, data: marshalIndented(p)},
		gatewayChange{path: lay.meta, data: marshalIndented(meta)},
	)
}

func revertGatewayChanges(
	meta map[string]json.RawMessage,
	state gatewayState,
	filtered []json.RawMessage,
	snaps map[string]snapshot,
	lay gatewayLayout,
) []gatewayChange {
	var changes []gatewayChange
	if appliedIsOurs(meta["appliedId"]) {
		if previousGatewayUsable(state, filtered, filepath.Dir(lay.profile)) {
			meta["appliedId"] = state.PreviousAppliedID
		} else {
			delete(meta, "appliedId")
		}
	}
	delete(meta, legacyEntriesKey)
	meta["entries"] = marshalCompact(filtered)
	if metaSnap := snaps[lay.meta]; metaSnap.exists {
		changes = append(changes, gatewayChange{path: lay.meta + ".revert.bak", data: metaSnap.data})
	}
	if cfgChange, ok := revertDeploymentModeChange(snaps[lay.cfg], state, snaps[lay.state].exists, lay.cfg); ok {
		changes = append(changes, cfgChange)
	}
	return append(changes,
		gatewayChange{path: lay.meta, data: marshalIndented(meta)},
		gatewayChange{path: lay.profile, remove: true},
		gatewayChange{path: lay.state, remove: true},
	)
}

func readDeploymentModeRaw(s snapshot) (json.RawMessage, bool) {
	if !s.exists {
		return nil, false
	}
	obj, err := object(s.data)
	if err != nil {
		return nil, false
	}
	raw, ok := obj["deploymentMode"]
	return raw, ok
}

func cfgHas3pMode(data []byte) bool {
	obj, err := object(data)
	if err != nil {
		return false
	}
	var mode string
	return json.Unmarshal(obj["deploymentMode"], &mode) == nil && mode == "3p"
}

// revertDeploymentModeChange puts back the deploymentMode saved at apply (absent stays absent); with no saved
// state, a leftover 3p goes to 1p so Desktop 19.x reopens on its own sign-in.
func revertDeploymentModeChange(s snapshot, state gatewayState, hasState bool, path string) (gatewayChange, bool) {
	switch {
	case state.PreviousModePresent && len(bytes.TrimSpace(state.PreviousMode)) > 0:
		return deploymentModeChange(s, path, bytes.TrimSpace(state.PreviousMode))
	case hasState:
		return deploymentModeChange(s, path, nil)
	case s.exists && cfgHas3pMode(s.data):
		return deploymentModeChange(s, path, json.RawMessage(`"1p"`))
	}
	return gatewayChange{}, false
}

// deploymentModeChange sets Claude-3p's persisted deploymentMode to next, or removes the key when next is nil.
func deploymentModeChange(s snapshot, path string, next json.RawMessage) (gatewayChange, bool) {
	obj := map[string]json.RawMessage{}
	if s.exists {
		var err error
		if obj, err = object(s.data); err != nil {
			return gatewayChange{}, false
		}
	}
	cur, present := obj["deploymentMode"]
	if next == nil {
		if !present {
			return gatewayChange{}, false
		}
		delete(obj, "deploymentMode")
	} else {
		if present && bytes.Equal(bytes.TrimSpace(cur), next) {
			return gatewayChange{}, false
		}
		obj["deploymentMode"] = next
	}
	return gatewayChange{path: path, data: marshalIndented(obj)}, true
}

func previousGatewayUsable(state gatewayState, filtered []json.RawMessage, library string) bool {
	var id string
	if !state.PreviousPresent || json.Unmarshal(state.PreviousAppliedID, &id) != nil || id == "" {
		return false
	}
	if strings.ContainsAny(id, `/\`) {
		return false
	}
	listed := false
	for _, e := range filtered {
		var row struct{ ID string }
		if json.Unmarshal(e, &row) == nil && row.ID == id {
			listed = true
			break
		}
	}
	if !listed {
		return false
	}
	fi, err := os.Stat(filepath.Join(library, id+".json"))
	return err == nil && fi.Mode().IsRegular()
}

func validateGatewayOptions(opts *GatewayOptions) error {
	u, err := url.Parse(opts.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("desktop: invalid gateway base URL %q", opts.BaseURL)
	}
	host := u.Hostname()
	if host != "127.0.0.1" && host != "::1" && host != "localhost" {
		return fmt.Errorf("desktop: gateway base URL %q must be loopback", opts.BaseURL)
	}
	if !filepath.IsAbs(opts.HelperPath) {
		return errors.New("desktop: credential helper must be an absolute path")
	}
	if opts.Profile == "" {
		opts.Profile = "claude-code"
	}
	if len(opts.Models) == 0 {
		return errors.New("desktop: at least one Claude model is required")
	}
	for k := range opts.Headers {
		if strings.EqualFold(k, "authorization") || strings.EqualFold(k, "proxy-authorization") || strings.EqualFold(k, "x-api-key") {
			return errors.New("desktop: authentication headers must come from the credential helper")
		}
	}
	return nil
}

func previewGatewayChanges(w io.Writer, changes []gatewayChange, headers map[string]string) error {
	if _, err := fmt.Fprintln(w, "NOTE: configLibrary layout and _meta.json are inferred; quit and reopen Desktop to apply."); err != nil {
		return err
	}
	if DesktopRunning() {
		if _, err := fmt.Fprintln(w, "WARNING: Claude Desktop is running; restart Claude Desktop to apply."); err != nil {
			return err
		}
	}
	for _, c := range changes {
		if c.remove {
			if _, err := fmt.Fprintf(w, "remove %s\n", c.path); err != nil {
				return err
			}
			continue
		}
		if filepath.Base(c.path) == "claude_desktop_config.json" {
			if _, err := fmt.Fprintf(w, "update %s (deploymentMode)\n", c.path); err != nil {
				return err
			}
			continue
		}
		if _, err := fmt.Fprintf(w, "write %s\n%s", c.path, redactHeaders(c.data, headers)); err != nil {
			return err
		}
	}
	return nil
}

func redactHeaders(data []byte, headers map[string]string) []byte {
	if len(headers) == 0 {
		return data
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(data, &doc) != nil || doc["inferenceCustomHeaders"] == nil {
		return data
	}
	masked := make(map[string]string, len(headers))
	for k := range headers {
		masked[k] = "<redacted>"
	}
	doc["inferenceCustomHeaders"] = marshalCompact(masked)
	return marshalIndented(doc)
}

func transactGateway(changes []gatewayChange, before map[string]snapshot, library string) error {
	created, err := ensureGatewayLibrary(library)
	if err != nil {
		return err
	}
	var touched []string
	for _, c := range changes {
		s := before[c.path]
		if (c.remove && !s.exists) || (!c.remove && s.exists && bytes.Equal(s.data, c.data)) {
			continue
		}
		touched = append(touched, c.path)
		if err := applyGatewayChange(c, s); err != nil {
			return rollbackGateway(fmt.Errorf("desktop: transaction %s: %w", c.path, err), touched, before, created, library)
		}
	}
	return nil
}

func ensureGatewayLibrary(library string) (bool, error) {
	if _, err := os.Stat(library); err == nil {
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return true, os.Mkdir(library, 0o700)
}

func applyGatewayChange(c gatewayChange, s snapshot) error {
	if c.remove {
		return os.Remove(c.path)
	}
	mode := os.FileMode(0o600)
	if s.exists {
		mode = s.mode
	}
	return fsx.WriteAtomic(c.path, c.data, mode)
}

func rollbackGateway(cause error, touched []string, before map[string]snapshot, created bool, library string) error {
	for _, p := range slices.Backward(touched) {
		s := before[p]
		var err error
		if s.exists {
			err = fsx.WriteAtomic(p, s.data, s.mode)
		} else if rmErr := os.Remove(p); !errors.Is(rmErr, os.ErrNotExist) {
			err = rmErr
		}
		if err != nil {
			cause = errors.Join(cause, fmt.Errorf("rollback %s: %w", p, err))
		}
	}
	if created {
		if err := os.Remove(library); err != nil {
			cause = errors.Join(cause, fmt.Errorf("rollback directory: %w", err))
		}
	}
	return cause
}

func marshalIndented(v any) []byte {
	b, _ := json.MarshalIndent(v, "", "  ")
	return append(b, '\n')
}

func marshalCompact(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}
