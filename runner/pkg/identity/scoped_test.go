package identity

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
)

// scopedSet returns a split Set with one scoped identity "ns-a" whose
// SelfSubjectReview answers user, and counters for token mints and reviews.
func scopedSet(user string) (s *Set, mints, reviews *atomic.Int32) {
	mints, reviews = &atomic.Int32{}, &atomic.Int32{}
	cs := fake.NewClientset()
	tokenReactor(cs, 10*time.Minute, nil)
	cs.PrependReactor("create", "serviceaccounts", func(k8stesting.Action) (bool, runtime.Object, error) {
		mints.Add(1)
		return false, nil, nil
	})
	cs.PrependReactor("create", "selfsubjectreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		reviews.Add(1)
		return true, &authenticationv1.SelfSubjectReview{Status: authenticationv1.SelfSubjectReviewStatus{UserInfo: authenticationv1.UserInfo{Username: user}}}, nil
	})
	c := &Clients{
		Name: ScopedPrefix + "ns-a", ServiceAccount: Username("nb", "rel-scoped-ns-a"), SAName: "rel-scoped-ns-a",
		Typed: cs, Tokens: NewTokenSource(cs, "nb", "rel-scoped-ns-a", nil),
	}
	reader := fakeIdentity(NameReader, Username("nb", "t-reader"), true, readerRights)
	return &Set{Split: true, Namespace: "nb", Reader: reader, Scoped: map[string]*Clients{"ns-a": c}, status: map[string]Status{}}, mints, reviews
}

func TestScopedToken_MintsPerCallAndProvesOnce(t *testing.T) {
	s, mints, reviews := scopedSet(Username("nb", "rel-scoped-ns-a"))
	ctx := context.Background()
	first, err := s.ScopedToken(ctx, "ns-a")
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.ScopedToken(ctx, "ns-a")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(first, "tok-rel-scoped-ns-a-") || first == second {
		t.Fatalf("tokens %q, %q: want a fresh token for the scoped account per call", first, second)
	}
	if mints.Load() != 2 || reviews.Load() != 1 {
		t.Fatalf("mints=%d reviews=%d, want 2 mints and 1 identity proof", mints.Load(), reviews.Load())
	}
	if st := s.ScopedStatuses()["ns-a"]; !st.OK {
		t.Fatalf("status %+v", st)
	}
	if _, inMain := s.Statuses()["ns-a"]; inMain {
		t.Fatal("scoped status must stay out of Statuses (Watch would recheck it forever)")
	}
}

func TestScopedToken_WrongIdentityRefusedAndReproved(t *testing.T) {
	s, _, reviews := scopedSet(Username("nb", "rel-runner-service-account"))
	for range 2 {
		if _, err := s.ScopedToken(context.Background(), "ns-a"); err == nil || !strings.Contains(err.Error(), "authenticates as") {
			t.Fatalf("err = %v, want identity proof failure", err)
		}
	}
	if reviews.Load() != 2 {
		t.Fatalf("reviews = %d: a failed proof must be retried on the next call", reviews.Load())
	}
	if st := s.ScopedStatuses()["ns-a"]; st.OK || st.Reason == "" {
		t.Fatalf("status %+v, want the failure recorded", st)
	}
}

func TestScopedToken_UnknownOrLegacyRefusedWithoutMint(t *testing.T) {
	s, mints, _ := scopedSet(Username("nb", "rel-scoped-ns-a"))
	for _, name := range []string{"", "reader", "writer", "exec", "ns-b"} {
		if _, err := s.ScopedToken(context.Background(), name); !errors.Is(err, ErrUnknownScoped) {
			t.Fatalf("%q: err = %v, want ErrUnknownScoped", name, err)
		}
	}
	s.Split = false
	if _, err := s.ScopedToken(context.Background(), "ns-a"); !errors.Is(err, ErrUnknownScoped) {
		t.Fatalf("legacy: err = %v", err)
	}
	if mints.Load() != 0 {
		t.Fatalf("minted %d tokens for refused names", mints.Load())
	}
}

func TestScopedToken_NegativeProbeAllowedIsOnlyAWarning(t *testing.T) {
	s, _, _ := scopedSet("")
	tokens := s.Scoped["ns-a"].Tokens
	// SelfSubjectReview not served, and the scoped identity's own rules allow
	// the negative probe: inconclusive, like the writer.
	s.Scoped["ns-a"] = fakeIdentity(ScopedPrefix+"ns-a", Username("nb", "t-scoped"), false, func(authorizationv1.ResourceAttributes) bool { return true })
	s.Scoped["ns-a"].Tokens = tokens
	if _, err := s.ScopedToken(context.Background(), "ns-a"); err != nil {
		t.Fatalf("err = %v, want an inconclusive proof to pass with a warning", err)
	}
	if st := s.ScopedStatuses()["ns-a"]; !st.OK || st.Warning == "" {
		t.Fatalf("status %+v, want OK with a warning", st)
	}
}

func TestNewSplit_ScopedOnTheAgentsOwnAccountsIsDropped(t *testing.T) {
	base := &rest.Config{Host: "https://192.0.2.10"}
	cs := fake.NewClientset()
	for _, sa := range []string{"rel-reader", "rel-writer", "rel-runner", "rel-script", "rel-script-write", "rel-scanner"} {
		s, err := NewSplit(base, cs, nil, Config{
			Namespace: "nb", ReaderSA: "rel-reader", WriterSA: "rel-writer",
			Own:    []string{"rel-runner", "rel-script", "rel-script-write", "rel-scanner"},
			Scoped: map[string]string{"x": sa, "ok": "team-ops"},
		}, nil)
		if err != nil {
			t.Fatalf("%s: %v (want the identity dropped, not an error)", sa, err)
		}
		if got := strings.Join(s.ScopedNames(), ","); got != "ok" {
			t.Fatalf("%s: ScopedNames = %q, want only ok", sa, got)
		}
		if !strings.Contains(s.DroppedScoped["x"], sa) {
			t.Fatalf("%s: DroppedScoped = %v", sa, s.DroppedScoped)
		}
		if _, err := s.ScopedToken(context.Background(), "x"); !errors.Is(err, ErrUnknownScoped) {
			t.Fatalf("%s: dropped identity token err = %v, want ErrUnknownScoped", sa, err)
		}
		if _, err := s.ScopedServiceAccount("x"); !errors.Is(err, ErrUnknownScoped) {
			t.Fatalf("%s: dropped identity SA err = %v", sa, err)
		}
	}
	s, err := NewSplit(base, cs, nil, Config{Namespace: "nb", ReaderSA: "rel-reader", Scoped: map[string]string{"b": "rel-scoped-b", "a": "rel-scoped-a"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(s.ScopedNames(), ","); got != "a,b" {
		t.Fatalf("ScopedNames = %q", got)
	}
	if s.Scoped["a"].ServiceAccount != Username("nb", "rel-scoped-a") {
		t.Fatalf("SA = %q", s.Scoped["a"].ServiceAccount)
	}
	if sa, err := s.ScopedServiceAccount("a"); err != nil || sa != "rel-scoped-a" {
		t.Fatalf("ScopedServiceAccount = %q, %v", sa, err)
	}
	if len(s.DroppedScoped) != 0 {
		t.Fatalf("DroppedScoped = %v", s.DroppedScoped)
	}
}
