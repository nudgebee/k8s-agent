package identity

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"
)

// ScopedPrefix starts the Clients.Name and status key of a scoped identity.
const ScopedPrefix = "scoped:"

// ErrUnknownScoped is returned for a scoped identity name the chart did not
// declare on this agent.
var ErrUnknownScoped = errors.New("scoped identity not declared on this agent (runner.scopedIdentities)")

// ScopedNames returns the declared scoped identity names, sorted.
func (s *Set) ScopedNames() []string {
	out := make([]string, 0, len(s.Scoped))
	for name := range s.Scoped {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// ScopedServiceAccount returns the ServiceAccount name of the declared scoped
// identity name, or ErrUnknownScoped.
func (s *Set) ScopedServiceAccount(name string) (string, error) {
	c, ok := s.Scoped[name]
	if !s.Split || !ok {
		return "", fmt.Errorf("scoped identity %q: %w", name, ErrUnknownScoped)
	}
	return c.SAName, nil
}

// ScopedToken mints a fresh short-lived token for the declared scoped
// identity name. The first time an identity is used, and again after a
// failed proof, it proves the token authenticates as that identity's
// ServiceAccount (SelfSubjectReview, or the negative probe); a failed proof
// refuses the call. There is no fallback to any other identity.
func (s *Set) ScopedToken(ctx context.Context, name string) (string, error) {
	if !s.Split {
		return "", fmt.Errorf("scoped identity %q: %w", name, ErrUnknownScoped)
	}
	c, ok := s.Scoped[name]
	if !ok {
		return "", fmt.Errorf("scoped identity %q: %w", name, ErrUnknownScoped)
	}
	if err := c.Tokens.mint(ctx); err != nil {
		s.setScopedStatus(name, Status{Reason: err.Error(), CheckedAt: time.Now()})
		return "", fmt.Errorf("scoped identity %q: %w", name, err)
	}
	token, err := c.Tokens.Token()
	if err != nil {
		return "", fmt.Errorf("scoped identity %q: %w", name, err)
	}
	s.mu.RLock()
	proven := s.scopedStatus[name].OK
	s.mu.RUnlock()
	if proven {
		return token, nil
	}
	warning, err := s.proveIdentity(ctx, c)
	if err != nil {
		s.setScopedStatus(name, Status{Reason: err.Error(), CheckedAt: time.Now()})
		return "", fmt.Errorf("scoped identity %q: %w", name, err)
	}
	s.setScopedStatus(name, Status{OK: true, Warning: warning, CheckedAt: time.Now()})
	return token, nil
}

// ScopedStatuses returns a copy of the scoped identities' last proof results.
func (s *Set) ScopedStatuses() map[string]Status {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]Status, len(s.scopedStatus))
	for k, v := range s.scopedStatus {
		out[k] = v
	}
	return out
}

func (s *Set) setScopedStatus(name string, st Status) {
	s.mu.Lock()
	if s.scopedStatus == nil {
		s.scopedStatus = map[string]Status{}
	}
	s.scopedStatus[name] = st
	s.mu.Unlock()
}
