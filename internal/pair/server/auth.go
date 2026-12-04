package server

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/pair/devices"
	"github.com/edotau/claude-code/internal/pair/proto"
)

const PairingTTL = 5 * time.Minute

var ErrChallenge = errors.New("pairing challenge is invalid, expired or already used")

type challenge struct {
	mu      sync.Mutex
	hash    [sha256.Size]byte
	expires time.Time
	active  bool
}

// PairURI is QR payload text. A fragment keeps the credential out of request targets and referrer headers.
func PairURI(address, token string) (string, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return "", errors.New("pairing address must be a Tailscale IP and port")
	}
	ip, err := netip.ParseAddr(host)
	n, portErr := strconv.Atoi(port)
	if err != nil || !tailnetAddress(ip) || portErr != nil || n < 1 || n > 65535 {
		return "", errors.New("invalid Tailscale pairing address")
	}
	if !proto.ValidToken(token, "ccp_", 16) {
		return "", ErrChallenge
	}
	fragment := url.Values{"c": {token}, "schema": {strconv.Itoa(proto.Schema)}}
	link := url.URL{Scheme: "http", Host: net.JoinHostPort(ip.String(), port), Path: "/pair", Fragment: fragment.Encode()}
	return link.String(), nil
}

// MintPairing is host-local only. Minting invalidates the previous challenge; restarting loses all challenges.
func (s *Server) MintPairing() (proto.PairChallenge, error) {
	token, err := randomToken("ccp_", 16)
	if err != nil {
		return proto.PairChallenge{}, err
	}
	uri, err := PairURI(s.Address(), token)
	if err != nil {
		return proto.PairChallenge{}, err
	}
	s.challenge.mu.Lock()
	defer s.challenge.mu.Unlock()
	expires := time.Now().Add(PairingTTL) // Retain the monotonic deadline even if the host's wall clock changes.
	s.challenge.hash, s.challenge.expires, s.challenge.active = sha256.Sum256([]byte(token)), expires, true
	return proto.PairChallenge{Schema: proto.Schema, Token: token, ExpiresAt: expires.UTC(), PairURI: uri}, nil
}

func randomToken(prefix string, size int) (string, error) {
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(data), nil
}

func (s *Server) redeem(request proto.PairAccept, identity Identity) (proto.PairResult, error) {
	s.challenge.mu.Lock()
	defer s.challenge.mu.Unlock()
	hash := sha256.Sum256([]byte(request.Token))
	if !s.challenge.active || !time.Now().Before(s.challenge.expires) ||
		subtle.ConstantTimeCompare(hash[:], s.challenge.hash[:]) != 1 {
		return proto.PairResult{}, ErrChallenge
	}
	token, err := randomToken("ccd_", 32)
	if err != nil {
		return proto.PairResult{}, err
	}
	id, err := randomToken("dev-", 4)
	if err != nil {
		return proto.PairResult{}, err
	}
	now := time.Now().UTC()
	device := devices.Device{
		DeviceID: proto.DeviceID(id), TailscaleNode: identity.Node, TailscaleUser: identity.User,
		Name: s.scrubber.String(request.Name), TokenHash: devices.HashToken(token), PairedAt: now, LastSeen: now,
	}
	if err := s.devices.Add(device); err != nil {
		return proto.PairResult{}, err
	}
	// Commit the registry before consuming the challenge; concurrent redeemers hold the same mutex.
	s.challenge.active, s.challenge.hash = false, [sha256.Size]byte{}
	return proto.PairResult{Schema: proto.Schema, Device: device.Registration(), Token: token}, nil
}

type admission struct {
	identity Identity
	device   devices.Device
	token    string
}

// admit is shared by every route and stream renewal. Only bootstrap and static assets omit a device token.
func (s *Server) admit(r *http.Request, paired bool) (admission, error) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return admission{}, devices.ErrUnauthorized
	}
	identity, err := WhoIs(r.Context(), host)
	if err != nil {
		return admission{}, devices.ErrUnauthorized
	}
	result := admission{identity: identity}
	if !paired {
		return result, nil
	}
	headers := r.Header.Values("Authorization")
	if len(headers) != 1 {
		return admission{}, devices.ErrUnauthorized
	}
	fields := strings.Fields(headers[0])
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
		return admission{}, devices.ErrUnauthorized
	}
	result.token = fields[1]
	result.device, err = s.devices.Authenticate(result.token, identity.Node, identity.User)
	return result, err
}
