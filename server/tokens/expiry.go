package tokens

import (
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"sync"
	"time"

	"github.com/dexidp/dex/storage"
)

// connectorExpiryOverride carries per-connector token lifetime overrides.
// A zero or nil field inherits the global value.
type connectorExpiryOverride struct {
	source           *storage.ConnectorExpiry // what the override was built from
	IDTokensValidFor time.Duration
	RefreshStrategy  *RefreshStrategy
}

// ExpiryPolicy resolves the effective token lifetimes for a connector: the
// global values, unless an override installed with Upsert says otherwise. The
// issuer, the refresh grant, introspection and the gRPC API all resolve
// through it, so an override installed by one is immediately visible to all of
// them.
//
// Overrides are installed from storage every time the connector cache or
// LookupRefreshToken reads a connector, so a change written by another replica
// or out-of-band (for example a Connector custom resource applied directly)
// applies from the next request that uses the connector.
type ExpiryPolicy struct {
	idTokensValidFor time.Duration
	refreshStrategy  *RefreshStrategy
	logger           *slog.Logger

	mu        sync.Mutex
	overrides map[string]connectorExpiryOverride
}

// NewExpiryPolicy returns a registry that resolves to the given global values
// until per-connector overrides are installed. The same global values are the
// ceilings an override may not loosen, and override refresh strategies run on
// the global strategy's clock, so both age tokens identically.
func NewExpiryPolicy(idTokensValidFor time.Duration, refresh *RefreshStrategy, logger *slog.Logger) *ExpiryPolicy {
	return &ExpiryPolicy{
		idTokensValidFor: idTokensValidFor,
		refreshStrategy:  refresh,
		logger:           logger,
		overrides:        make(map[string]connectorExpiryOverride),
	}
}

// IDTokensValidFor returns the lifetime of ID tokens issued through the given
// connector.
func (e *ExpiryPolicy) IDTokensValidFor(connID string) time.Duration {
	e.mu.Lock()
	o := e.overrides[connID]
	e.mu.Unlock()
	if o.IDTokensValidFor != 0 {
		return o.IDTokensValidFor
	}
	return e.idTokensValidFor
}

// RefreshStrategy returns the refresh-token strategy for tokens issued through
// the given connector.
func (e *ExpiryPolicy) RefreshStrategy(connID string) *RefreshStrategy {
	e.mu.Lock()
	o := e.overrides[connID]
	e.mu.Unlock()
	if o.RefreshStrategy != nil {
		return o.RefreshStrategy
	}
	return e.refreshStrategy
}

// Validate rejects a per-connector override that loosens the global policy,
// without installing it. The gRPC API uses it to fail a write before anything
// is persisted.
func (e *ExpiryPolicy) Validate(ce *storage.ConnectorExpiry) error {
	_, loosened, err := e.build(ce)
	return errors.Join(err, loosened)
}

// Upsert installs the given storage.ConnectorExpiry as the connector's override;
// nil clears it. A field looser than the global value, which happens when the
// global is lowered after the override was stored, is clamped to it with a
// warning. An invalid field is an error and leaves the installed override alone.
func (e *ExpiryPolicy) Upsert(connID string, ce *storage.ConnectorExpiry) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if ce == nil {
		delete(e.overrides, connID)
		return nil
	}
	if o, ok := e.overrides[connID]; ok && reflect.DeepEqual(o.source, ce) {
		return nil
	}
	override, loosened, err := e.build(ce)
	if err != nil {
		return err
	}
	if loosened != nil {
		e.logger.Warn("connector expiry override is looser than the global config, using the global value", "connector_id", connID, "err", loosened)
	}
	e.overrides[connID] = override
	return nil
}

// build parses a per-connector override into a connectorExpiryOverride. The
// globals serve as both the inheritance defaults for fields left unset and the
// ceilings an override may not loosen: a looser field keeps the global value and
// is reported in loosened, while a malformed one fails the build.
func (e *ExpiryPolicy) build(ce *storage.ConnectorExpiry) (override connectorExpiryOverride, loosened, err error) {
	if ce == nil {
		return override, nil, nil
	}
	override.source = ce

	rotate := true
	now := time.Now
	idTokens := e.idTokensValidFor
	var absolute, valid, reuse time.Duration
	if g := e.refreshStrategy; g != nil {
		rotate, absolute, valid, reuse, now = g.rotate, g.absoluteLifetime, g.validIfNotUsedFor, g.reuseInterval, g.now
	}

	type field struct {
		name  string
		value string
		zero  zeroMeaning
		dst   *time.Duration
	}
	fields := []field{{"expiry.idTokens", ce.IDTokens, zeroInvalid, &idTokens}}
	rt := ce.RefreshTokens
	if rt != nil {
		fields = append(fields,
			field{"expiry.refreshTokens.absoluteLifetime", rt.AbsoluteLifetime, zeroUnlimited, &absolute},
			field{"expiry.refreshTokens.validIfNotUsedFor", rt.ValidIfNotUsedFor, zeroUnlimited, &valid},
			field{"expiry.refreshTokens.reuseInterval", rt.ReuseInterval, zeroStrictest, &reuse},
		)
	}
	for _, f := range fields {
		if f.value == "" {
			continue
		}
		d, err := parseOverride(f.name, f.value, f.zero)
		if err != nil {
			return connectorExpiryOverride{}, nil, err
		}
		if err := checkCeiling(f.name, d, *f.dst, f.zero); err != nil {
			loosened = errors.Join(loosened, err)
			continue
		}
		*f.dst = d
	}
	override.IDTokensValidFor = idTokens
	if rt == nil {
		return override, loosened, nil
	}

	if rt.DisableRotation != nil {
		// Rotation-enabled is the stricter policy: an override may enable
		// rotation the global disabled, never the reverse.
		if *rt.DisableRotation && rotate {
			loosened = errors.Join(loosened, errors.New("expiry.refreshTokens.disableRotation cannot disable rotation when it is enabled globally"))
		} else {
			rotate = !*rt.DisableRotation
		}
	}
	override.RefreshStrategy = NewRefreshStrategy(rotate, absolute, valid, reuse, now)
	return override, loosened, nil
}

// zeroMeaning is what an explicit zero duration means for an override field.
type zeroMeaning int

const (
	zeroStrictest zeroMeaning = iota // an ordinary value, the lowest one
	zeroUnlimited                    // RefreshStrategy treats 0 as "expiration disabled"
	zeroInvalid
)

// parseOverride parses a per-connector duration.
func parseOverride(field, value string, zero zeroMeaning) (time.Duration, error) {
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("parse %s: %v", field, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("%s must not be negative, got %v", field, d)
	}
	if zero == zeroInvalid && d == 0 {
		return 0, fmt.Errorf("%s must be positive, got %v", field, d)
	}
	return d, nil
}

// checkCeiling enforces that a per-connector duration is at least as strict as
// the global ceiling. A ceiling of 0 means the global sets none.
func checkCeiling(field string, d, ceiling time.Duration, zero zeroMeaning) error {
	if ceiling <= 0 {
		return nil
	}
	if d > ceiling {
		return fmt.Errorf("%s (%s) exceeds the global value (%s)", field, d, ceiling)
	}
	if zero == zeroUnlimited && d == 0 {
		return fmt.Errorf("%s cannot be 0 (disables expiration) when the global value (%s) is set", field, ceiling)
	}
	return nil
}
