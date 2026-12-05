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

	"github.com/edotau/claude-code/internal/ops/remote/devices"
	"github.com/edotau/claude-code/internal/ops/remote/devices/proto"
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

// grant is the scope a redeemed code receives (D6): view unless the host asked for drive when serving.
func (s *Server) grant() proto.Scope {
	if s.config.Grant == proto.Drive {
		return proto.Drive
	}
	return proto.View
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
		Name: s.scrubber.String(request.Name), Scope: s.grant(), TokenHash: devices.HashToken(token),
		PairedAt: now, LastSeen: now,
	}
	if err := s.devices.Add(device); err != nil {
		return proto.PairResult{}, err
	}
	// Commit the registry before consuming the challenge; concurrent redeemers hold the same mutex.
	s.challenge.active, s.challenge.hash = false, [sha256.Size]byte{}
	return proto.PairResult{Schema: proto.Schema, Device: device.Registration(), Token: token}, nil
}

// admission is one admitted caller; key names the principal so renewals and request ids stay bound to it.
type admission struct {
	identity Identity
	device   devices.Device
	scope    proto.Scope
	token    string
	key      string
}

var (
	errLoopback      = errors.New("loopback serves the API only")
	errLoopbackToken = errors.New("loopback callers use the harness session token")
)

// admit is shared by every route and stream renewal. Only bootstrap and static assets omit a credential.
func (s *Server) admit(r *http.Request, api bool) (admission, error) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return admission{}, devices.ErrUnauthorized
	}
	token, hasToken := bearer(r)
	if ip, err := netip.ParseAddr(host); err == nil && ip.IsLoopback() {
		if !api {
			return admission{}, errLoopback
		}
		if !hasToken || s.config.Loopback == nil || !s.config.Loopback(token) {
			return admission{}, errLoopbackToken
		}
		return admission{scope: proto.Drive, token: token, key: "loopback"}, nil
	}
	identity, err := WhoIs(r.Context(), host)
	if err != nil {
		return admission{}, devices.ErrUnauthorized
	}
	if !api {
		return admission{identity: identity}, nil
	}
	return s.admitTailnet(identity, token, hasToken)
}

// admitTailnet applies the level: tailnet admits the host's own user bare, always takes only approvals.
func (s *Server) admitTailnet(identity Identity, token string, hasToken bool) (admission, error) {
	result := admission{identity: identity, token: token}
	switch {
	case hasToken && s.config.Level == proto.Always:
		approval, err := s.devices.AuthenticateApproval(token, identity.Node, identity.User, s.serveID)
		result.scope, result.key = approval.Scope, "approval:"+approval.ID
		return result, err
	case hasToken:
		device, err := s.devices.Authenticate(token, identity.Node, identity.User)
		result.device, result.scope, result.key = device, device.Scope, "device:"+string(device.DeviceID)
		if result.scope == "" {
			result.scope = proto.View
		}
		return result, err
	case s.config.Level == proto.Tailnet && s.sameUser(identity):
		result.scope, result.key = proto.Drive, "node:"+identity.Node
		return result, nil
	}
	return admission{}, devices.ErrUnauthorized
}

// sameUser never matches a tagged node: tags have no user, and neither side may be empty.
func (s *Server) sameUser(identity Identity) bool {
	return identity.User != "" && identity.User == s.self.User
}

func bearer(r *http.Request) (string, bool) {
	headers := r.Header.Values("Authorization")
	if len(headers) != 1 {
		return "", false
	}
	fields := strings.Fields(headers[0])
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
		return "", false
	}
	return fields[1], true
}
