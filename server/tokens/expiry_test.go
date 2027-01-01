package tokens

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/storage"
)

func TestExpiryPolicyValidate(t *testing.T) {
	disableRotation := true
	enableRotation := false
	tests := []struct {
		name            string
		expiry          *storage.ConnectorExpiry
		idTokens        time.Duration
		global          *RefreshStrategy
		wantErrContains string
	}{
		{name: "nil expiry"},
		{
			name:     "idTokens within ceiling",
			expiry:   &storage.ConnectorExpiry{IDTokens: "10m"},
			idTokens: time.Hour,
		},
		{
			name:            "idTokens exceeds ceiling",
			expiry:          &storage.ConnectorExpiry{IDTokens: "48h"},
			idTokens:        24 * time.Hour,
			wantErrContains: "expiry.idTokens (48h0m0s) exceeds the global value",
		},
		{
			name:            "idTokens of zero is rejected",
			expiry:          &storage.ConnectorExpiry{IDTokens: "0s"},
			idTokens:        24 * time.Hour,
			wantErrContains: "expiry.idTokens must be positive",
		},
		{
			name:            "idTokens of zero is rejected even without ceiling",
			expiry:          &storage.ConnectorExpiry{IDTokens: "0s"},
			wantErrContains: "expiry.idTokens must be positive",
		},
		{
			name:   "global unset means no ceiling",
			expiry: &storage.ConnectorExpiry{IDTokens: "48h"},
		},
		{
			name:            "invalid duration rejected even without ceiling",
			expiry:          &storage.ConnectorExpiry{RefreshTokens: &storage.ConnectorRefreshExpiry{AbsoluteLifetime: "not-a-duration"}},
			wantErrContains: "parse expiry.refreshTokens.absoluteLifetime",
		},
		{
			name:            "negative duration rejected even without ceiling",
			expiry:          &storage.ConnectorExpiry{RefreshTokens: &storage.ConnectorRefreshExpiry{AbsoluteLifetime: "-1h"}},
			wantErrContains: "expiry.refreshTokens.absoluteLifetime must not be negative",
		},
		{
			name:            "refresh absoluteLifetime exceeds ceiling",
			expiry:          &storage.ConnectorExpiry{RefreshTokens: &storage.ConnectorRefreshExpiry{AbsoluteLifetime: "100h"}},
			global:          NewRefreshStrategy(true, 24*time.Hour, 0, 0, nil),
			wantErrContains: "expiry.refreshTokens.absoluteLifetime (100h0m0s) exceeds the global value",
		},
		{
			name:            "refresh absoluteLifetime of zero disables and is rejected",
			expiry:          &storage.ConnectorExpiry{RefreshTokens: &storage.ConnectorRefreshExpiry{AbsoluteLifetime: "0s"}},
			global:          NewRefreshStrategy(true, 24*time.Hour, 0, 0, nil),
			wantErrContains: "expiry.refreshTokens.absoluteLifetime cannot be 0",
		},
		{
			name:            "refresh validIfNotUsedFor of zero disables and is rejected",
			expiry:          &storage.ConnectorExpiry{RefreshTokens: &storage.ConnectorRefreshExpiry{ValidIfNotUsedFor: "0s"}},
			global:          NewRefreshStrategy(true, 0, time.Hour, 0, nil),
			wantErrContains: "expiry.refreshTokens.validIfNotUsedFor cannot be 0",
		},
		{
			name:   "refresh reuseInterval of zero is stricter, accepted",
			expiry: &storage.ConnectorExpiry{RefreshTokens: &storage.ConnectorRefreshExpiry{ReuseInterval: "0s"}},
			global: NewRefreshStrategy(true, 0, 0, 3*time.Second, nil),
		},
		{
			name:            "disableRotation cannot loosen global",
			expiry:          &storage.ConnectorExpiry{RefreshTokens: &storage.ConnectorRefreshExpiry{DisableRotation: &disableRotation}},
			wantErrContains: "disableRotation cannot disable rotation when it is enabled globally",
		},
		{
			name:   "enabling rotation when globally disabled is a tightening",
			expiry: &storage.ConnectorExpiry{RefreshTokens: &storage.ConnectorRefreshExpiry{DisableRotation: &enableRotation}},
			global: NewRefreshStrategy(false, 0, 0, 0, nil),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := NewExpiryPolicy(tc.idTokens, tc.global, slog.New(slog.DiscardHandler)).Validate(tc.expiry)
			if tc.wantErrContains == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.wantErrContains)
		})
	}
}

func TestExpiryIDTokensValidFor(t *testing.T) {
	e := NewExpiryPolicy(time.Hour, nil, slog.New(slog.DiscardHandler))
	require.NoError(t, e.Upsert("shortlived", &storage.ConnectorExpiry{IDTokens: "5m"}))
	require.NoError(t, e.Upsert("refreshonly", &storage.ConnectorExpiry{
		RefreshTokens: &storage.ConnectorRefreshExpiry{AbsoluteLifetime: "1h"},
	}))

	require.Equal(t, 5*time.Minute, e.IDTokensValidFor("shortlived"),
		"per-connector override should win")
	require.Equal(t, time.Hour, e.IDTokensValidFor("refreshonly"),
		"refresh-only override should fall back to global for ID tokens")
	require.Equal(t, time.Hour, e.IDTokensValidFor("unknown"),
		"missing entry should fall back to global")
}

func TestExpiryRefreshStrategy(t *testing.T) {
	global := NewRefreshStrategy(true, 0, 30*time.Minute, 3*time.Second, nil)

	e := NewExpiryPolicy(time.Hour, global, slog.New(slog.DiscardHandler))
	require.NoError(t, e.Upsert("custom", &storage.ConnectorExpiry{
		RefreshTokens: &storage.ConnectorRefreshExpiry{AbsoluteLifetime: "1h"},
	}))
	require.NoError(t, e.Upsert("idonly", &storage.ConnectorExpiry{IDTokens: "1m"}))

	custom := e.RefreshStrategy("custom")
	require.NotSame(t, global, custom, "per-connector override should win")
	require.Equal(t, time.Hour, custom.AbsoluteLifetime())
	require.Equal(t, 30*time.Minute, custom.validIfNotUsedFor,
		"unset fields should inherit from the global strategy")
	require.Equal(t, 3*time.Second, custom.reuseInterval,
		"unset fields should inherit from the global strategy")
	require.True(t, custom.RotationEnabled(),
		"unset rotation should inherit from the global strategy")
	require.Same(t, global, e.RefreshStrategy("idonly"),
		"id-token-only override should fall back to global")
	require.Same(t, global, e.RefreshStrategy("unknown"),
		"missing entry should fall back to global")
}

func TestExpiryUpsert(t *testing.T) {
	e := NewExpiryPolicy(time.Hour, nil, slog.New(slog.DiscardHandler))

	// Accept a tighter override.
	require.NoError(t, e.Upsert("c1", &storage.ConnectorExpiry{IDTokens: "5m"}))
	require.Equal(t, 5*time.Minute, e.IDTokensValidFor("c1"))

	// Reject an invalid override; the installed one is left untouched.
	require.ErrorContains(t, e.Upsert("c1", &storage.ConnectorExpiry{IDTokens: "0s"}), "must be positive")
	require.Equal(t, 5*time.Minute, e.IDTokensValidFor("c1"))

	// Clearing the override via nil reverts to the global.
	require.NoError(t, e.Upsert("c1", nil))
	require.Equal(t, time.Hour, e.IDTokensValidFor("c1"))
}

func TestExpiryOverrideUsesGlobalClock(t *testing.T) {
	// t0 is far in the future so a strategy running on wall time instead of
	// the global strategy's clock gives the opposite answer.
	t0 := time.Date(2050, 1, 1, 0, 0, 0, 0, time.UTC)
	now := func() time.Time { return t0.Add(2 * time.Minute) }

	e := NewExpiryPolicy(time.Hour, NewRefreshStrategy(true, 0, 0, 0, now), slog.New(slog.DiscardHandler))
	require.NoError(t, e.Upsert("c", &storage.ConnectorExpiry{
		RefreshTokens: &storage.ConnectorRefreshExpiry{ValidIfNotUsedFor: "1m"},
	}))

	s := e.RefreshStrategy("c")
	require.True(t, s.ExpiredBecauseUnused(t0),
		"override strategy must age tokens on the global strategy's clock")
	require.False(t, s.ExpiredBecauseUnused(t0.Add(90*time.Second)))
}

func TestExpiryUpsertClampsToGlobal(t *testing.T) {
	disableRotation := true
	e := NewExpiryPolicy(time.Hour, NewRefreshStrategy(true, 24*time.Hour, 2*time.Hour, 3*time.Second, nil), slog.New(slog.DiscardHandler))
	require.NoError(t, e.Upsert("c", &storage.ConnectorExpiry{
		IDTokens: "48h",
		RefreshTokens: &storage.ConnectorRefreshExpiry{
			DisableRotation:   &disableRotation,
			AbsoluteLifetime:  "0s", // would disable expiration
			ValidIfNotUsedFor: "1h",
			ReuseInterval:     "10s",
		},
	}))

	require.Equal(t, time.Hour, e.IDTokensValidFor("c"))
	s := e.RefreshStrategy("c")
	require.True(t, s.RotationEnabled())
	require.Equal(t, 24*time.Hour, s.absoluteLifetime)
	require.Equal(t, time.Hour, s.validIfNotUsedFor, "a stricter field must survive")
	require.Equal(t, 3*time.Second, s.reuseInterval)
}

func TestExpiryIDTokensValidForClient(t *testing.T) {
	e := NewExpiryPolicy(time.Hour, nil, slog.New(slog.DiscardHandler))
	require.NoError(t, e.Upsert("conn", &storage.ConnectorExpiry{IDTokens: "10m"}))

	tests := []struct {
		name   string
		connID string
		client *storage.Client
		want   time.Duration
	}{
		{"nil client", "conn", nil, 10 * time.Minute},
		{"client without override", "conn", &storage.Client{ID: "c"}, 10 * time.Minute},
		{"client stricter than connector", "conn", &storage.Client{ID: "c", Expiry: &storage.ConnectorExpiry{IDTokens: "5m"}}, 5 * time.Minute},
		{"connector stricter than client", "conn", &storage.Client{ID: "c", Expiry: &storage.ConnectorExpiry{IDTokens: "30m"}}, 10 * time.Minute},
		{"client override without connector override", "other", &storage.Client{ID: "c", Expiry: &storage.ConnectorExpiry{IDTokens: "30m"}}, 30 * time.Minute},
		{"looser client override is clamped", "other", &storage.Client{ID: "c", Expiry: &storage.ConnectorExpiry{IDTokens: "48h"}}, time.Hour},
		{"invalid client override is ignored", "conn", &storage.Client{ID: "c", Expiry: &storage.ConnectorExpiry{IDTokens: "bogus"}}, 10 * time.Minute},
		{"refresh-only client override", "conn", &storage.Client{ID: "c", Expiry: &storage.ConnectorExpiry{
			RefreshTokens: &storage.ConnectorRefreshExpiry{AbsoluteLifetime: "1h"},
		}}, 10 * time.Minute},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, e.IDTokensValidForClient(tc.connID, tc.client))
		})
	}
}

func TestExpiryRefreshStrategyForClient(t *testing.T) {
	enableRotation := false
	global := NewRefreshStrategy(false, 0, 0, 3*time.Second, nil)
	e := NewExpiryPolicy(time.Hour, global, slog.New(slog.DiscardHandler))
	require.NoError(t, e.Upsert("conn", &storage.ConnectorExpiry{
		RefreshTokens: &storage.ConnectorRefreshExpiry{AbsoluteLifetime: "24h", ReuseInterval: "2s"},
	}))

	require.Same(t, global, e.RefreshStrategyForClient("other", nil))
	require.Same(t, global, e.RefreshStrategyForClient("other", &storage.Client{ID: "c"}))
	require.Same(t, global, e.RefreshStrategyForClient("other", &storage.Client{ID: "c", Expiry: &storage.ConnectorExpiry{IDTokens: "1m"}}),
		"id-token-only client override should not replace the refresh strategy")

	client := &storage.Client{ID: "c", Expiry: &storage.ConnectorExpiry{
		RefreshTokens: &storage.ConnectorRefreshExpiry{
			DisableRotation:   &enableRotation,
			AbsoluteLifetime:  "48h",
			ValidIfNotUsedFor: "1h",
			ReuseInterval:     "1s",
		},
	}}
	s := e.RefreshStrategyForClient("conn", client)
	require.True(t, s.RotationEnabled(), "rotation enabled on either side wins")
	require.Equal(t, 24*time.Hour, s.absoluteLifetime, "the shorter lifetime wins")
	require.Equal(t, time.Hour, s.validIfNotUsedFor, "a limit wins over no limit")
	require.Equal(t, time.Second, s.reuseInterval, "the shorter reuse interval wins")

	client.Expiry.RefreshTokens.AbsoluteLifetime = "12h"
	require.Equal(t, 12*time.Hour, e.RefreshStrategyForClient("conn", client).absoluteLifetime,
		"the client override is read on each call")

	client.Expiry.RefreshTokens.AbsoluteLifetime = "bogus"
	require.Equal(t, 24*time.Hour, e.RefreshStrategyForClient("conn", client).absoluteLifetime,
		"an invalid client override is ignored")
}

func TestExpiryRefreshStrategyForClientNoGlobal(t *testing.T) {
	e := NewExpiryPolicy(time.Hour, nil, slog.New(slog.DiscardHandler))
	s := e.RefreshStrategyForClient("conn", &storage.Client{ID: "c", Expiry: &storage.ConnectorExpiry{
		RefreshTokens: &storage.ConnectorRefreshExpiry{AbsoluteLifetime: "1h"},
	}})
	require.NotNil(t, s)
	require.Equal(t, time.Hour, s.absoluteLifetime)
}

func TestExpiryRefreshStrategyForClientUnsetReuse(t *testing.T) {
	// The default global reuse interval is 0, which is "unset", not a limit.
	// A client that sets 30s must keep it. An explicit connector 0s is a real
	// value and wins over the client. A client that sets only another field
	// must not drop the connector's interval.
	e := NewExpiryPolicy(time.Hour, NewRefreshStrategy(true, 0, 0, 0, nil), slog.New(slog.DiscardHandler))
	require.NoError(t, e.Upsert("conn", &storage.ConnectorExpiry{
		RefreshTokens: &storage.ConnectorRefreshExpiry{ReuseInterval: "2s"},
	}))
	require.NoError(t, e.Upsert("explicit-zero", &storage.ConnectorExpiry{
		RefreshTokens: &storage.ConnectorRefreshExpiry{ReuseInterval: "0s"},
	}))

	client := &storage.Client{ID: "c", Expiry: &storage.ConnectorExpiry{
		RefreshTokens: &storage.ConnectorRefreshExpiry{ReuseInterval: "30s"},
	}}
	require.Equal(t, 30*time.Second, e.RefreshStrategyForClient("other", client).reuseInterval,
		"a client interval wins over an unset global 0")
	require.Equal(t, 2*time.Second, e.RefreshStrategyForClient("conn", client).reuseInterval,
		"the shorter connector interval wins")
	require.Equal(t, time.Duration(0), e.RefreshStrategyForClient("explicit-zero", client).reuseInterval,
		"an explicit connector 0s is a real value")

	absoluteOnly := &storage.Client{ID: "c", Expiry: &storage.ConnectorExpiry{
		RefreshTokens: &storage.ConnectorRefreshExpiry{AbsoluteLifetime: "1h"},
	}}
	require.Equal(t, 2*time.Second, e.RefreshStrategyForClient("conn", absoluteOnly).reuseInterval,
		"a client that sets only another field keeps the connector interval")
	require.Equal(t, time.Hour, e.RefreshStrategyForClient("conn", absoluteOnly).absoluteLifetime)
}

func TestExpiryCheckClients(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	e := NewExpiryPolicy(time.Hour, NewRefreshStrategy(true, 24*time.Hour, 0, 0, nil), logger)

	e.CheckClients([]storage.Client{
		{ID: "plain"},
		{ID: "strict", Expiry: &storage.ConnectorExpiry{IDTokens: "5m"}},
		{ID: "loose", Expiry: &storage.ConnectorExpiry{IDTokens: "48h"}},
		{ID: "broken", Expiry: &storage.ConnectorExpiry{RefreshTokens: &storage.ConnectorRefreshExpiry{AbsoluteLifetime: "bogus"}}},
	})

	out := buf.String()
	require.Equal(t, 2, strings.Count(out, "level=WARN"), out)
	require.Contains(t, out, "client_id=loose")
	require.Contains(t, out, "client_id=broken")
	require.NotContains(t, out, "client_id=strict")
	require.NotContains(t, out, "client_id=plain")
}
