package devices

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// Peer is a host this machine calls; its bearer, when it has one, lives in the vault under TokenName.
type Peer struct {
	Name     string `json:"name"`
	URL      string `json:"url"` // http://<tailnet ip>:<port>; the host checks the Host header against it
	HasToken bool   `json:"has_token"`
}

var peerName = textx.LazyRegexp(`^[a-z0-9][a-z0-9-]{0,62}$`)

func ValidPeerName(name string) bool { return peerName().MatchString(name) }

// TokenName is the vault secret holding a peer's bearer; secrets never go in peers.json.
func TokenName(name string) string {
	return "DEVICES_PEER_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_")) + "_TOKEN"
}

func peersPath(stateDir string) string { return filepath.Join(stateDir, "devices", "peers.json") }

func LoadPeers(stateDir string) ([]Peer, error) {
	data, err := os.ReadFile(peersPath(stateDir))
	if errors.Is(err, os.ErrNotExist) {
		return []Peer{}, nil
	}
	if err != nil {
		return nil, err
	}
	var doc struct {
		Peers []Peer `json:"peers"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("decode peers: %w", err)
	}
	return doc.Peers, nil
}

func FindPeer(stateDir, name string) (Peer, error) {
	peers, err := LoadPeers(stateDir)
	if err != nil {
		return Peer{}, err
	}
	for _, p := range peers {
		if p.Name == name {
			return p, nil
		}
	}
	return Peer{}, fmt.Errorf("no peer %q (run claude-code remote devices --connect %s)", name, name)
}

// SavePeer adds or replaces one record by name.
func SavePeer(stateDir string, peer Peer) error {
	if !ValidPeerName(peer.Name) {
		return errors.New("peer name must be lower-case letters, digits and dashes")
	}
	peers, err := LoadPeers(stateDir)
	if err != nil {
		return err
	}
	peers = slices.DeleteFunc(peers, func(p Peer) bool { return p.Name == peer.Name })
	peers = append(peers, peer)
	slices.SortFunc(peers, func(a, b Peer) int { return strings.Compare(a.Name, b.Name) })
	data, err := json.MarshalIndent(map[string]any{"schema": 1, "peers": peers}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(peersPath(stateDir)), 0o700); err != nil {
		return err
	}
	return fsx.WriteAtomic(peersPath(stateDir), append(data, '\n'), 0o600)
}
