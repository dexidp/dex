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

// IDTokensValidForClient returns the lifetime of ID tokens issued through the
// given connector to the given client: the shorter of the connector's and the
// client's value. The client override is read from client on each call, not
// cached, so a client updated or deleted through another replica takes effect
// on its next token. An invalid client override is ignored with a warning, and
// one looser than the global value is clamped to it.
func (e *ExpiryPolicy) IDTokensValidForClient(connID string, client *storage.Client) time.Duration {
	d := e.IDTokensValidFor(connID)
	o := e.clientOverride(client)
	if o.IDTokensValidFor != 0 && o.IDTokensValidFor < d {
		return o.IDTokensValidFor
	}
	return d
}

// RefreshStrategyForClient returns the refresh-token strategy for tokens issued
// through the given connector to the given client, combining both overrides
// field by field: the stricter value wins, and a limit set on one side wins
// over 0 (no limit) on the other. Rotation is enabled when either enables it.
func (e *ExpiryPolicy) RefreshStrategyForClient(connID string, client *storage.Client) *RefreshStrategy {
	s := e.RefreshStrategy(connID)
	o := e.clientOverride(client)
	if o.RefreshStrategy == nil {
		return s
	}
	rt := client.Expiry.RefreshTokens
	c := o.RefreshStrategy
	// No connector or global strategy to combine with. build already resolved
	// the client override against the (absent) global ceilings.
	if s == nil {
		return c
	}
	rotate := s.rotate
	if rt.DisableRotation != nil {
		rotate = s.rotate || c.rotate
	}
	absolute := s.absoluteLifetime
	if rt.AbsoluteLifetime != "" {
		absolute = stricterLimit(s.absoluteLifetime, c.absoluteLifetime)
	}
	valid := s.validIfNotUsedFor
	if rt.ValidIfNotUsedFor != "" {
		valid = stricterLimit(s.validIfNotUsedFor, c.validIfNotUsedFor)
	}
	// A reuse interval left unset is not 0. The default global value is 0, and
	// min would throw away a 30s set by the client, or the connector's interval
	// when the client only sets another field.
	reuse := s.reuseInterval
	if rt.ReuseInterval != "" {
		reuse = stricterReuse(s.reuseInterval, e.connectorSetReuse(connID), c.reuseInterval)
	}
	return NewRefreshStrategy(rotate, absolute, valid, reuse, s.now)
}

// stricterReuse returns the shorter reuse interval. An unset base of 0 is not
// a limit, so the client's value stands. An interval either side set, including
// an explicit 0, is a real value and the shorter one wins.
func stricterReuse(base time.Duration, baseSet bool, client time.Duration) time.Duration {
	if !baseSet && base == 0 {
		return client
	}
	return min(base, client)
}

// connectorSetReuse reports whether the connector's stored override sets a
// reuse interval. The resolved strategy cannot say so: an unset interval and
// an explicit 0 are the same duration.
func (e *ExpiryPolicy) connectorSetReuse(connID string) bool {
	e.mu.Lock()
	o := e.overrides[connID]
	e.mu.Unlock()
	return o.source != nil && o.source.RefreshTokens != nil && o.source.RefreshTokens.ReuseInterval != ""
}

// stricterLimit returns the shorter of two lifetimes where 0 means no limit.
func stricterLimit(a, b time.Duration) time.Duration {
	if a == 0 {
		return b
	}
	if b == 0 {
		return a
	}
	return min(a, b)
}

// clientOverride parses a client's expiry override against the global values.
// The zero override, which inherits everything, is returned for a nil client, a
// client without an override, or an invalid one.
func (e *ExpiryPolicy) clientOverride(client *storage.Client) connectorExpiryOverride {
	if client == nil || client.Expiry == nil {
		return connectorExpiryOverride{}
	}
	o, loosened, err := e.build(client.Expiry)
	if err != nil {
		e.logger.Warn("ignoring invalid client expiry override", "client_id", client.ID, "err", err)
		return connectorExpiryOverride{}
	}
	if loosened != nil {
		e.logger.Debug("client expiry override is looser than the global config, using the global value", "client_id", client.ID, "err", loosened)
	}
	return o
}

// CheckClients logs a warning for each client whose expiry override is invalid
// or looser than the global config. The global values only change on restart,
// so the server calls it once at startup.
func (e *ExpiryPolicy) CheckClients(clients []storage.Client) {
	for _, c := range clients {
		if c.Expiry == nil {
			continue
		}
		_, loosened, err := e.build(c.Expiry)
		switch {
		case err != nil:
			e.logger.Warn("client expiry override is invalid and is ignored", "client_id", c.ID, "err", err)
		case loosened != nil:
			e.logger.Warn("client expiry override is looser than the global config, using the global value", "client_id", c.ID, "err", loosened)
		}
	}
}
