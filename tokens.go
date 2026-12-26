package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Scopes a token can carry. Admin rights are not a scope: they stay with
// ADMIN_TOKENS and basic auth.
const (
	// scopeFull is everything a device token could always do.
	scopeFull = "full"
	// scopeOpen sees the door and opens it: state, capabilities, events,
	// devices, snapshots and the open action. No live video, listening,
	// talking, history, answering or settings.
	scopeOpen = "open"
)

func validScope(s string) bool { return s == scopeFull || s == scopeOpen }

// tokenFlushEvery bounds how often last-use times reach the disk: every
// request updates them in memory, so writing each one would turn the polling
// app into a stream of writes.
const tokenFlushEvery = time.Minute

const maxTokenName = 64

var (
	errNoTokenStore  = errors.New("no token store configured")
	errTokenNotFound = errors.New("token not found")
)

// managedToken is one entry of the token file. The secret itself is never
// stored, only its sha256.
type managedToken struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	SHA256     string     `json:"sha256"`
	Scope      string     `json:"scope"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	LastIP     string     `json:"last_ip,omitempty"`
}

func (t *managedToken) expired(now time.Time) bool {
	return t.ExpiresAt != nil && !now.Before(*t.ExpiresAt)
}

type tokenFile struct {
	Version int             `json:"version"`
	Tokens  []*managedToken `json:"tokens"`
}

// tokenStore keeps the managed tokens in memory and in TOKENS_FILE. An empty
// path means no store: env tokens still work, nothing can be created.
type tokenStore struct {
	path string
	log  *slog.Logger
	now  func() time.Time

	mu     sync.Mutex
	tokens []*managedToken
	byHash map[string]*managedToken
	dirty  bool
}

// tokensPath is TOKENS_FILE, or tokens.json in the first systemd state
// directory, or nothing.
func tokensPath() string {
	if p := strings.TrimSpace(os.Getenv("TOKENS_FILE")); p != "" {
		return p
	}
	if dirs := strings.TrimSpace(os.Getenv("STATE_DIRECTORY")); dirs != "" {
		return filepath.Join(strings.Split(dirs, ":")[0], "tokens.json")
	}
	return ""
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// newTokenStore loads the file at path. A missing file is an empty store; a
// file that cannot be read or parsed is an error, so a typo never silently
// locks every shared token out.
func newTokenStore(path string, log *slog.Logger) (*tokenStore, error) {
	s := &tokenStore{path: path, log: log, now: time.Now, byHash: map[string]*managedToken{}}
	if path == "" {
		return s, nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read tokens file: %w", err)
	}
	var f tokenFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("parse tokens file %s: %w", path, err)
	}
	for _, t := range f.Tokens {
		if t == nil || t.ID == "" || len(t.SHA256) != sha256.Size*2 || !validScope(t.Scope) {
			return nil, fmt.Errorf("tokens file %s: bad entry", path)
		}
		s.tokens = append(s.tokens, t)
		s.byHash[t.SHA256] = t
	}
	return s, nil
}

func (s *tokenStore) enabled() bool { return s != nil && s.path != "" }

// saveLocked writes list atomically: a temporary file in the same directory,
// fsynced and renamed over the old one, mode 0600.
func (s *tokenStore) saveLocked(list []*managedToken) error {
	if list == nil {
		list = []*managedToken{}
	}
	raw, err := json.MarshalIndent(tokenFile{Version: 1, Tokens: list}, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tokens-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.path)
}

// lookup finds a live managed token and records its use in memory. Unknown,
// revoked and expired tokens all answer false.
func (s *tokenStore) lookup(token, ip string) (*managedToken, bool) {
	if s == nil || token == "" {
		return nil, false
	}
	h := hashToken(token)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.byHash[h]
	if !ok || t.expired(now) {
		return nil, false
	}
	used := now.UTC().Truncate(time.Second)
	t.LastUsedAt = &used
	t.LastIP = ip
	s.dirty = true
	cp := *t
	return &cp, true
}

// flush writes the last-use times if any changed since the last write.
func (s *tokenStore) flush() error {
	if !s.enabled() {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.dirty {
		return nil
	}
	if err := s.saveLocked(s.tokens); err != nil {
		return err
	}
	s.dirty = false
	return nil
}

// flushLoop flushes every tokenFlushEvery until ctx ends.
func (s *tokenStore) flushLoop(ctx context.Context, every time.Duration) {
	if !s.enabled() {
		return
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := s.flush(); err != nil {
				s.log.Error("tokens flush", "err", err)
			}
		}
	}
}

func newSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func newTokenID() (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// create adds a token and returns its entry and the secret, which is never
// available again.
func (s *tokenStore) create(name, scope string, expires *time.Time) (managedToken, string, error) {
	if !s.enabled() {
		return managedToken{}, "", errNoTokenStore
	}
	secret, err := newSecret()
	if err != nil {
		return managedToken{}, "", err
	}
	id, err := newTokenID()
	if err != nil {
		return managedToken{}, "", err
	}
	t := &managedToken{
		ID:        id,
		Name:      name,
		SHA256:    hashToken(secret),
		Scope:     scope,
		CreatedAt: s.now().UTC().Truncate(time.Second),
		ExpiresAt: expires,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	list := append(append([]*managedToken{}, s.tokens...), t)
	if err := s.saveLocked(list); err != nil {
		return managedToken{}, "", err
	}
	s.tokens = list
	s.byHash[t.SHA256] = t
	s.dirty = false
	return *t, secret, nil
}

type tokenPatch struct {
	name      *string
	scope     *string
	setExpiry bool
	expiresAt *time.Time
}

func (s *tokenStore) update(id string, p tokenPatch) (managedToken, error) {
	if !s.enabled() {
		return managedToken{}, errNoTokenStore
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.indexLocked(id)
	if idx < 0 {
		return managedToken{}, errTokenNotFound
	}
	next := *s.tokens[idx]
	if p.name != nil {
		next.Name = *p.name
	}
	if p.scope != nil {
		next.Scope = *p.scope
	}
	if p.setExpiry {
		next.ExpiresAt = p.expiresAt
	}
	list := append([]*managedToken{}, s.tokens...)
	list[idx] = &next
	if err := s.saveLocked(list); err != nil {
		return managedToken{}, err
	}
	s.tokens = list
	s.byHash[next.SHA256] = &next
	s.dirty = false
	return next, nil
}

// revoke removes a token; the next request carrying it gets 401.
func (s *tokenStore) revoke(id string) error {
	if !s.enabled() {
		return errNoTokenStore
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.indexLocked(id)
	if idx < 0 {
		return errTokenNotFound
	}
	gone := s.tokens[idx]
	list := append(append([]*managedToken{}, s.tokens[:idx]...), s.tokens[idx+1:]...)
	if err := s.saveLocked(list); err != nil {
		return err
	}
	s.tokens = list
	delete(s.byHash, gone.SHA256)
	s.dirty = false
	return nil
}

func (s *tokenStore) indexLocked(id string) int {
	for i, t := range s.tokens {
		if t.ID == id {
			return i
		}
	}
	return -1
}

func (s *tokenStore) list() []managedToken {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]managedToken, 0, len(s.tokens))
	for _, t := range s.tokens {
		out = append(out, *t)
	}
	return out
}

// principal is who made a request, resolved once by withAuth.
type principal struct {
	scope   string
	admin   bool
	tokenID string
}

type principalKey struct{}

func withPrincipal(r *http.Request, p principal) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), principalKey{}, p))
}

// scopeOf is the caller's scope. A request that never went through withAuth
// (no AUTH_PASS on loopback, or a handler called directly) is full.
func scopeOf(r *http.Request) string {
	if p, ok := r.Context().Value(principalKey{}).(principal); ok && p.scope != "" {
		return p.scope
	}
	return scopeFull
}

// fullScope refuses callers whose token is limited to opening the door.
func (a *app) fullScope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if scopeOf(r) != scopeFull {
			writeScopeDenied(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (a *app) fullScopeFunc(next http.HandlerFunc) http.HandlerFunc {
	return a.fullScope(next).ServeHTTP
}

func writeScopeDenied(w http.ResponseWriter) {
	writeJSON(w, http.StatusForbidden, map[string]string{"error": "Este token solo permite abrir la puerta", "code": "scope"})
}

// adminGate is adminOnly without the doorbell requirement: tokens exist on
// every kind of door.
func (a *app) adminGate(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.isAdmin(r) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "Hace falta un token de administrador", "code": "forbidden"})
			return
		}
		next(w, r)
	}
}

// tokenView is a token as the API shows it: never the secret, never the hash.
type tokenView struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Scope      string     `json:"scope"`
	Admin      bool       `json:"admin"`
	Source     string     `json:"source"` // "managed" or "env"
	ReadOnly   bool       `json:"read_only"`
	CreatedAt  *time.Time `json:"created_at,omitempty"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	Expired    bool       `json:"expired"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	LastIP     string     `json:"last_ip,omitempty"`
	// Token is the secret, present only in the answer to POST.
	Token string `json:"token,omitempty"`
}

func managedView(t managedToken, now time.Time) tokenView {
	created := t.CreatedAt
	return tokenView{
		ID: t.ID, Name: t.Name, Scope: t.Scope, Source: "managed",
		CreatedAt: &created, ExpiresAt: t.ExpiresAt, Expired: t.expired(now),
		LastUsedAt: t.LastUsedAt, LastIP: t.LastIP,
	}
}

type tokensResponse struct {
	// Store says whether tokens can be created here (TOKENS_FILE or a state
	// directory is configured).
	Store  bool        `json:"store"`
	Tokens []tokenView `json:"tokens"`
}

func (a *app) handleListTokens(w http.ResponseWriter, r *http.Request) {
	now := a.tokens.now()
	out := tokensResponse{Store: a.tokens.enabled(), Tokens: []tokenView{}}
	for i := range a.cfg.adminTokens {
		out.Tokens = append(out.Tokens, tokenView{
			ID: "env-admin-" + strconv.Itoa(i+1), Name: "ADMIN_TOKENS #" + strconv.Itoa(i+1),
			Scope: scopeFull, Admin: true, Source: "env", ReadOnly: true,
		})
	}
	for i := range a.cfg.tokens {
		out.Tokens = append(out.Tokens, tokenView{
			ID: "env-device-" + strconv.Itoa(i+1), Name: "DEVICE_TOKENS #" + strconv.Itoa(i+1),
			Scope: scopeFull, Source: "env", ReadOnly: true,
		})
	}
	for _, t := range a.tokens.list() {
		out.Tokens = append(out.Tokens, managedView(t, now))
	}
	writeJSON(w, http.StatusOK, out)
}

// readTokenBody decodes a JSON object keeping fields apart, so PATCH can tell
// a missing expires_at (keep) from null (never expires).
func readTokenBody(r *http.Request) (map[string]json.RawMessage, error) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<14))
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, errors.New("bad json")
	}
	return fields, nil
}

func parseTokenName(raw json.RawMessage) (string, error) {
	var name string
	if err := json.Unmarshal(raw, &name); err != nil {
		return "", errors.New("name must be a string")
	}
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > maxTokenName {
		return "", fmt.Errorf("name must be 1-%d characters", maxTokenName)
	}
	return name, nil
}

func parseTokenScope(raw json.RawMessage) (string, error) {
	var scope string
	if err := json.Unmarshal(raw, &scope); err != nil || !validScope(scope) {
		return "", errors.New(`scope must be "full" or "open"`)
	}
	return scope, nil
}

// parseExpiry reads expires_at: null means never, otherwise an RFC 3339 time
// in the future.
func parseExpiry(raw json.RawMessage, now time.Time) (*time.Time, error) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, errors.New("expires_at must be an RFC 3339 time or null")
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil, errors.New("expires_at must be an RFC 3339 time or null")
	}
	if !t.After(now) {
		return nil, errors.New("expires_at must be in the future")
	}
	t = t.UTC()
	return &t, nil
}

func badToken(w http.ResponseWriter, err error) {
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error(), "code": "bad_request"})
}

func (a *app) tokenFail(w http.ResponseWriter, op string, err error) {
	switch {
	case errors.Is(err, errNoTokenStore):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Este servidor no tiene dónde guardar tokens (TOKENS_FILE)", "code": "no_token_store"})
	case errors.Is(err, errTokenNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Ese token no existe", "code": "not_found"})
	default:
		a.log.Error("tokens", "op", op, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "No se pudo guardar el token", "code": "store_failed"})
	}
}

func (a *app) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	fields, err := readTokenBody(r)
	if err != nil {
		badToken(w, err)
		return
	}
	rawName, ok := fields["name"]
	if !ok {
		badToken(w, errors.New("name is required"))
		return
	}
	name, err := parseTokenName(rawName)
	if err != nil {
		badToken(w, err)
		return
	}
	scope := scopeFull
	if raw, ok := fields["scope"]; ok {
		if scope, err = parseTokenScope(raw); err != nil {
			badToken(w, err)
			return
		}
	}
	var expires *time.Time
	if raw, ok := fields["expires_at"]; ok {
		if expires, err = parseExpiry(raw, a.tokens.now()); err != nil {
			badToken(w, err)
			return
		}
	}
	t, secret, err := a.tokens.create(name, scope, expires)
	if err != nil {
		a.tokenFail(w, "create", err)
		return
	}
	a.log.Info("token created", "id", t.ID, "name", t.Name, "scope", t.Scope)
	view := managedView(t, a.tokens.now())
	view.Token = secret
	writeJSON(w, http.StatusCreated, view)
}

// refuseEnvToken answers for the env tokens GET lists: they live in the
// config and only change there.
func refuseEnvToken(w http.ResponseWriter, id string) bool {
	if !strings.HasPrefix(id, "env-") {
		return false
	}
	writeJSON(w, http.StatusConflict, map[string]string{"error": "Este token está en la configuración del servidor y solo se cambia allí", "code": "read_only"})
	return true
}

func (a *app) handleUpdateToken(w http.ResponseWriter, r *http.Request) {
	if refuseEnvToken(w, r.PathValue("id")) {
		return
	}
	fields, err := readTokenBody(r)
	if err != nil {
		badToken(w, err)
		return
	}
	var p tokenPatch
	if raw, ok := fields["name"]; ok {
		name, err := parseTokenName(raw)
		if err != nil {
			badToken(w, err)
			return
		}
		p.name = &name
	}
	if raw, ok := fields["scope"]; ok {
		scope, err := parseTokenScope(raw)
		if err != nil {
			badToken(w, err)
			return
		}
		p.scope = &scope
	}
	if raw, ok := fields["expires_at"]; ok {
		if p.expiresAt, err = parseExpiry(raw, a.tokens.now()); err != nil {
			badToken(w, err)
			return
		}
		p.setExpiry = true
	}
	t, err := a.tokens.update(r.PathValue("id"), p)
	if err != nil {
		a.tokenFail(w, "update", err)
		return
	}
	a.log.Info("token updated", "id", t.ID, "name", t.Name, "scope", t.Scope)
	writeJSON(w, http.StatusOK, managedView(t, a.tokens.now()))
}

func (a *app) handleRevokeToken(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if refuseEnvToken(w, id) {
		return
	}
	if err := a.tokens.revoke(id); err != nil {
		a.tokenFail(w, "revoke", err)
		return
	}
	a.log.Info("token revoked", "id", id)
	w.WriteHeader(http.StatusNoContent)
}
