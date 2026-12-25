// Package conformance provides conformance tests for storage implementations.
package conformance

import (
	"crypto/mldsa"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/kylelemons/godebug/pretty"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/dexidp/dex/storage"
)

const keyRoundTripPayload = "storage-keys-round-trip"

// ensure that values being tested on never expire.
var neverExpire = time.Now().UTC().Add(time.Hour * 24 * 365 * 100)

// defaultAuthTime is a non-zero time used as AuthTime default in tests.
// testUnsetAuthTime covers the zero value separately.
var defaultAuthTime = time.Now().UTC()

type subTest struct {
	name string
	run  func(t *testing.T, s storage.Storage)
}

func runTests(t *testing.T, newStorage func(t *testing.T) storage.Storage, tests []subTest) {
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := newStorage(t)
			test.run(t, s)
			s.Close()
		})
	}
}

// RunTests runs a set of conformance tests against a storage. newStorage should
// return an initialized but empty storage. The storage will be closed at the
// end of each test run.
func RunTests(t *testing.T, newStorage func(t *testing.T) storage.Storage) {
	runTests(t, newStorage, []subTest{
		{"AuthCodeCRUD", testAuthCodeCRUD},
		{"AuthRequestCRUD", testAuthRequestCRUD},
		{"ClientCRUD", testClientCRUD},
		{"RefreshTokenCRUD", testRefreshTokenCRUD},
		{"PasswordCRUD", testPasswordCRUD},
		{"PasswordUniqueUserID", testPasswordUniqueUserID},
		{"PasswordConcurrentCreateSameUserID", testPasswordConcurrentCreateSameUserID},
		{"PasswordConcurrentUpdateAndCreate", testPasswordConcurrentUpdateAndCreate},
		{"KeysCRUD", testKeysCRUD},
		{"OfflineSessionCRUD", testOfflineSessionCRUD},
		{"ConnectorCRUD", testConnectorCRUD},
		{"GarbageCollection", testGC},
		{"GarbageCollectionDue", testGCDue},
		{"TimezoneSupport", testTimezones},
		{"DeviceRequestCRUD", testDeviceRequestCRUD},
		{"DeviceTokenCRUD", testDeviceTokenCRUD},
		{"UserIdentityCRUD", testUserIdentityCRUD},
		{"AuthSessionCRUD", testAuthSessionCRUD},
		{"AuthSessionLogoutState", testAuthSessionLogoutState},
		{"UnsetAuthTime", testUnsetAuthTime},
		{"UnsetBlockedUntil", testUnsetBlockedUntil},
	})
}

func mustLoadJWK(b string) *jose.JSONWebKey {
	var jwt jose.JSONWebKey
	if err := jwt.UnmarshalJSON([]byte(b)); err != nil {
		panic(err)
	}
	return &jwt
}

func mustBeErrNotFound(t *testing.T, kind string, err error) {
	switch {
	case err == nil:
		t.Errorf("deleting nonexistent %s should return an error", kind)
	case err != storage.ErrNotFound:
		t.Errorf("deleting %s expected storage.ErrNotFound, got %v", kind, err)
	}
}

func mustBeErrAlreadyExists(t *testing.T, kind string, err error) {
	switch {
	case err == nil:
		t.Errorf("attempting to create an existing %s should return an error", kind)
	case err != storage.ErrAlreadyExists:
		t.Errorf("creating an existing %s expected storage.ErrAlreadyExists, got %v", kind, err)
	}
}

func requireSigningKeyRoundTripUsable(t *testing.T, keys storage.Keys) {
	t.Helper()

	if keys.SigningKey == nil || keys.SigningKey.Algorithm == "" {
		return
	}
	require.NotNil(t, keys.SigningKeyPub)

	alg := jose.SignatureAlgorithm(keys.SigningKey.Algorithm)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: alg, Key: keys.SigningKey}, nil)
	require.NoError(t, err)

	signed, err := signer.Sign([]byte(keyRoundTripPayload))
	require.NoError(t, err)

	compact, err := signed.CompactSerialize()
	require.NoError(t, err)

	jws, err := jose.ParseSigned(compact, []jose.SignatureAlgorithm{alg})
	require.NoError(t, err)

	payload, err := jws.Verify(keys.SigningKeyPub)
	require.NoError(t, err)
	require.Equal(t, []byte(keyRoundTripPayload), payload)
}

func testAuthRequestCRUD(t *testing.T, s storage.Storage) {
	ctx := t.Context()
	codeChallenge := storage.PKCE{
		CodeChallenge:       "code_challenge_test",
		CodeChallengeMethod: "plain",
	}

	a1 := storage.AuthRequest{
		ID:                  storage.NewID(),
		ClientID:            "client1",
		ResponseTypes:       []string{"code"},
		Scopes:              []string{"openid", "email"},
		RedirectURI:         "https://localhost:80/callback",
		Nonce:               "foo",
		State:               "bar",
		ForceApprovalPrompt: true,
		LoggedIn:            true,
		Expiry:              neverExpire,
		AuthTime:            defaultAuthTime,
		ConnectorID:         "ldap",
		ConnectorData:       []byte(`{"some":"data"}`),
		Claims: storage.Claims{
			UserID:        "1",
			Username:      "jane",
			Email:         "jane.doe@example.com",
			EmailVerified: true,
			Groups:        []string{"a", "b"},
		},
		PKCE:    codeChallenge,
		HMACKey: []byte("hmac_key"),
	}

	identity := storage.Claims{Email: "foobar"}

	if err := s.CreateAuthRequest(ctx, a1); err != nil {
		t.Fatalf("failed creating auth request: %v", err)
	}

	// Attempt to create same AuthRequest twice.
	err := s.CreateAuthRequest(ctx, a1)
	mustBeErrAlreadyExists(t, "auth request", err)

	a2 := storage.AuthRequest{
		ID:                  storage.NewID(),
		ClientID:            "client2",
		ResponseTypes:       []string{"code"},
		Scopes:              []string{"openid", "email"},
		RedirectURI:         "https://localhost:80/callback",
		Nonce:               "bar",
		State:               "foo",
		ForceApprovalPrompt: true,
		LoggedIn:            true,
		Expiry:              neverExpire,
		AuthTime:            defaultAuthTime,
		ConnectorID:         "ldap",
		ConnectorData:       []byte(`{"some":"data"}`),
		Claims: storage.Claims{
			UserID:        "2",
			Username:      "john",
			Email:         "john.doe@example.com",
			EmailVerified: true,
			Groups:        []string{"a"},
		},
		HMACKey: []byte("hmac_key"),
	}

	if err := s.CreateAuthRequest(ctx, a2); err != nil {
		t.Fatalf("failed creating auth request: %v", err)
	}

	if err := s.UpdateAuthRequest(ctx, a1.ID, func(old storage.AuthRequest) (storage.AuthRequest, error) {
		old.Claims = identity
		old.ConnectorID = "connID"
		return old, nil
	}); err != nil {
		t.Fatalf("failed to update auth request: %v", err)
	}

	got, err := s.GetAuthRequest(ctx, a1.ID)
	if err != nil {
		t.Fatalf("failed to get auth req: %v", err)
	}
	if !reflect.DeepEqual(got.Claims, identity) {
		t.Fatalf("update failed, wanted identity=%#v got %#v", identity, got.Claims)
	}

	if !reflect.DeepEqual(got.PKCE, codeChallenge) {
		t.Fatalf("storage does not support PKCE, wanted challenge=%#v got %#v", codeChallenge, got.PKCE)
	}

	if err := s.DeleteAuthRequest(ctx, a1.ID); err != nil {
		t.Fatalf("failed to delete auth request: %v", err)
	}

	if err := s.DeleteAuthRequest(ctx, a2.ID); err != nil {
		t.Fatalf("failed to delete auth request: %v", err)
	}

	_, err = s.GetAuthRequest(ctx, a1.ID)
	mustBeErrNotFound(t, "auth request", err)
}

func testAuthCodeCRUD(t *testing.T, s storage.Storage) {
	ctx := t.Context()
	a1 := storage.AuthCode{
		ID:          storage.NewID(),
		ClientID:    "client1",
		RedirectURI: "https://localhost:80/callback",
		Nonce:       "foobar",
		Scopes:      []string{"openid", "email"},
		Expiry:      neverExpire,
		AuthTime:    defaultAuthTime,
		// Explicitly persisted: at its zero value it round-trips even when dropped.
		SessionID:     storage.NewID(),
		ConnectorID:   "ldap",
		ConnectorData: []byte(`{"some":"data"}`),
		PKCE: storage.PKCE{
			CodeChallenge:       "12345",
			CodeChallengeMethod: "Whatever",
		},
		Claims: storage.Claims{
			UserID:        "1",
			Username:      "jane",
			Email:         "jane.doe@example.com",
			EmailVerified: true,
			Groups:        []string{"a", "b"},
		},
	}

	if err := s.CreateAuthCode(ctx, a1); err != nil {
		t.Fatalf("failed creating auth code: %v", err)
	}

	a2 := storage.AuthCode{
		ID:            storage.NewID(),
		ClientID:      "client2",
		RedirectURI:   "https://localhost:80/callback",
		Nonce:         "foobar",
		Scopes:        []string{"openid", "email"},
		Expiry:        neverExpire,
		AuthTime:      defaultAuthTime,
		ConnectorID:   "ldap",
		ConnectorData: []byte(`{"some":"data"}`),
		Claims: storage.Claims{
			UserID:        "2",
			Username:      "john",
			Email:         "john.doe@example.com",
			EmailVerified: true,
			Groups:        []string{"a"},
		},
	}

	// Attempt to create same AuthCode twice.
	err := s.CreateAuthCode(ctx, a1)
	mustBeErrAlreadyExists(t, "auth code", err)

	if err := s.CreateAuthCode(ctx, a2); err != nil {
		t.Fatalf("failed creating auth code: %v", err)
	}

	got, err := s.GetAuthCode(ctx, a1.ID)
	if err != nil {
		t.Fatalf("failed to get auth code: %v", err)
	}
	if a1.Expiry.Unix() != got.Expiry.Unix() {
		t.Errorf("auth code expiry did not match want=%s vs got=%s", a1.Expiry, got.Expiry)
	}
	got.Expiry = a1.Expiry     // time fields do not compare well
	got.AuthTime = a1.AuthTime // time fields do not compare well
	if diff := pretty.Compare(a1, got); diff != "" {
		t.Errorf("auth code retrieved from storage did not match: %s", diff)
	}

	if err := s.DeleteAuthCode(ctx, a1.ID); err != nil {
		t.Fatalf("delete auth code: %v", err)
	}

	if err := s.DeleteAuthCode(ctx, a2.ID); err != nil {
		t.Fatalf("delete auth code: %v", err)
	}

	_, err = s.GetAuthCode(ctx, a1.ID)
	mustBeErrNotFound(t, "auth code", err)
}

func testClientCRUD(t *testing.T, s storage.Storage) {
	ctx := t.Context()
	id1 := storage.NewID()
	c1 := storage.Client{
		ID:                id1,
		Secret:            "foobar",
		RedirectURIs:      []string{"foo://bar.com/", "https://auth.example.com"},
		Name:              "dex client",
		LogoURL:           "https://goo.gl/JIyzIC",
		AllowedConnectors: []string{"github", "google"},
		GrantTypes:        []string{"authorization_code", "refresh_token"},
		// Explicitly persisted fields: at their zero values they round-trip even
		// when a backend drops them.
		BackchannelLogoutURI:   "https://auth.example.com/backchannel-logout",
		PostLogoutRedirectURIs: []string{"https://auth.example.com/"},
		RefreshTokenLifetime:   storage.RefreshTokenLifetimeSession,
		ClientCredentialsClaims: &storage.ClientCredentialsClaims{
			Groups: []string{"admins", "developers"},
		},
	}
	err := s.DeleteClient(ctx, id1)
	mustBeErrNotFound(t, "client", err)

	if err := s.CreateClient(ctx, c1); err != nil {
		t.Fatalf("create client: %v", err)
	}

	// Attempt to create same Client twice.
	err = s.CreateClient(ctx, c1)
	mustBeErrAlreadyExists(t, "client", err)

	id2 := storage.NewID()
	c2 := storage.Client{
		ID:           id2,
		Secret:       "barfoo",
		RedirectURIs: []string{"foo://bar.com/", "https://auth.example.com"},
		Name:         "dex client",
		LogoURL:      "https://goo.gl/JIyzIC",
	}

	if err := s.CreateClient(ctx, c2); err != nil {
		t.Fatalf("create client: %v", err)
	}

	getAndCompare := func(_ string, want storage.Client) {
		gc, err := s.GetClient(ctx, id1)
		if err != nil {
			t.Errorf("get client: %v", err)
			return
		}
		if diff := pretty.Compare(want, gc); diff != "" {
			t.Errorf("client retrieved from storage did not match: %s", diff)
		}
	}

	getAndCompare(id1, c1)

	newSecret := "barfoo"
	err = s.UpdateClient(ctx, id1, func(old storage.Client) (storage.Client, error) {
		old.Secret = newSecret
		return old, nil
	})
	if err != nil {
		t.Errorf("update client: %v", err)
	}
	c1.Secret = newSecret
	getAndCompare(id1, c1)

	// An update carries those same fields, not just the one it changes.
	err = s.UpdateClient(ctx, id1, func(old storage.Client) (storage.Client, error) {
		old.RefreshTokenLifetime = storage.RefreshTokenLifetimeStandalone
		old.GrantTypes = []string{"client_credentials"}
		old.BackchannelLogoutURI = "https://auth.example.com/logout-2"
		old.ClientCredentialsClaims = &storage.ClientCredentialsClaims{Groups: []string{"operators"}}
		return old, nil
	})
	if err != nil {
		t.Errorf("update client: %v", err)
	}
	c1.RefreshTokenLifetime = storage.RefreshTokenLifetimeStandalone
	c1.GrantTypes = []string{"client_credentials"}
	c1.BackchannelLogoutURI = "https://auth.example.com/logout-2"
	c1.ClientCredentialsClaims = &storage.ClientCredentialsClaims{Groups: []string{"operators"}}
	getAndCompare(id1, c1)

	// Clearing ClientCredentialsClaims reads back as nil.
	err = s.UpdateClient(ctx, id1, func(old storage.Client) (storage.Client, error) {
		old.ClientCredentialsClaims = nil
		return old, nil
	})
	if err != nil {
		t.Errorf("update client: %v", err)
	}
	c1.ClientCredentialsClaims = nil
	getAndCompare(id1, c1)

	err = s.UpdateClient(ctx, id1, func(old storage.Client) (storage.Client, error) {
		old.GrantTypes = nil
		return old, nil
	})
	if err != nil {
		t.Errorf("clear client grant types: %v", err)
	}
	c1.GrantTypes = nil
	getAndCompare(id1, c1)

	// Verify SSOSharedWith nil vs empty slice roundtrip.
	err = s.UpdateClient(ctx, id1, func(old storage.Client) (storage.Client, error) {
		old.SSOSharedWith = []string{}
		return old, nil
	})
	if err != nil {
		t.Fatalf("update client ssoSharedWith to empty: %v", err)
	}
	gc, err := s.GetClient(ctx, id1)
	if err != nil {
		t.Fatalf("get client: %v", err)
	}
	if gc.SSOSharedWith == nil {
		t.Error("expected empty slice for SSOSharedWith, got nil")
	}
	if len(gc.SSOSharedWith) != 0 {
		t.Errorf("expected empty SSOSharedWith, got %v", gc.SSOSharedWith)
	}

	// Verify nil SSOSharedWith stays nil after roundtrip.
	err = s.UpdateClient(ctx, id1, func(old storage.Client) (storage.Client, error) {
		old.SSOSharedWith = nil
		return old, nil
	})
	if err != nil {
		t.Fatalf("update client ssoSharedWith to nil: %v", err)
	}
	gc, err = s.GetClient(ctx, id1)
	if err != nil {
		t.Fatalf("get client: %v", err)
	}
	if gc.SSOSharedWith != nil {
		t.Errorf("expected nil SSOSharedWith, got %v", gc.SSOSharedWith)
	}

	listClientsByID := func() map[string]storage.Client {
		clients, err := s.ListClients(ctx)
		if err != nil {
			t.Fatalf("list clients: %v", err)
		}
		byID := make(map[string]storage.Client, len(clients))
		for _, c := range clients {
			byID[c.ID] = c
		}
		return byID
	}

	// ListClients must return each client exactly as GetClient does.
	listed := listClientsByID()
	for _, id := range []string{id1, id2} {
		want, err := s.GetClient(ctx, id)
		if err != nil {
			t.Fatalf("get client: %v", err)
		}
		got, ok := listed[id]
		if !ok {
			t.Errorf("client %q missing from list", id)
			continue
		}
		if diff := pretty.Compare(want, got); diff != "" {
			t.Errorf("listed client %q did not match: %s", id, diff)
		}
	}

	if err := s.DeleteClient(ctx, id1); err != nil {
		t.Fatalf("delete client: %v", err)
	}

	if _, ok := listClientsByID()[id1]; ok {
		t.Errorf("deleted client %q still listed", id1)
	}

	if err := s.DeleteClient(ctx, id2); err != nil {
		t.Fatalf("delete client: %v", err)
	}

	_, err = s.GetClient(ctx, id1)
	mustBeErrNotFound(t, "client", err)
}

func testRefreshTokenCRUD(t *testing.T, s storage.Storage) {
	ctx := t.Context()
	id := storage.NewID()
	refresh := storage.RefreshToken{
		ID:            id,
		Token:         "bar",
		ObsoleteToken: "",
		Nonce:         "foo",
		ClientID:      "client_id",
		ConnectorID:   "client_secret",
		Scopes:        []string{"openid", "email", "profile"},
		CreatedAt:     time.Now().UTC().Round(time.Millisecond),
		LastUsed:      time.Now().UTC().Round(time.Millisecond),
		Claims: storage.Claims{
			UserID:        "1",
			Username:      "jane",
			Email:         "jane.doe@example.com",
			EmailVerified: true,
			Groups:        []string{"a", "b"},
		},
		ConnectorData: []byte(`{"some":"data"}`),
	}
	if err := s.CreateRefresh(ctx, refresh); err != nil {
		t.Fatalf("create refresh token: %v", err)
	}

	// Attempt to create same Refresh Token twice.
	err := s.CreateRefresh(ctx, refresh)
	mustBeErrAlreadyExists(t, "refresh token", err)

	getAndCompare := func(id string, want storage.RefreshToken) {
		gr, err := s.GetRefresh(ctx, id)
		if err != nil {
			t.Errorf("get refresh: %v", err)
			return
		}

		if diff := pretty.Compare(gr.CreatedAt.UnixNano(), gr.CreatedAt.UnixNano()); diff != "" {
			t.Errorf("refresh token created timestamp retrieved from storage did not match: %s", diff)
		}

		if diff := pretty.Compare(gr.LastUsed.UnixNano(), gr.LastUsed.UnixNano()); diff != "" {
			t.Errorf("refresh token last used timestamp retrieved from storage did not match: %s", diff)
		}

		gr.CreatedAt = time.Time{}
		gr.LastUsed = time.Time{}
		want.CreatedAt = time.Time{}
		want.LastUsed = time.Time{}

		if diff := pretty.Compare(want, gr); diff != "" {
			t.Errorf("refresh token retrieved from storage did not match: %s", diff)
		}
	}

	getAndCompare(id, refresh)

	id2 := storage.NewID()
	refresh2 := storage.RefreshToken{
		ID:            id2,
		Token:         "bar_2",
		ObsoleteToken: refresh.Token,
		Nonce:         "foo_2",
		ClientID:      "client_id_2",
		ConnectorID:   "client_secret",
		Scopes:        []string{"openid", "email", "profile"},
		CreatedAt:     time.Now().UTC().Round(time.Millisecond),
		LastUsed:      time.Now().UTC().Round(time.Millisecond),
		Claims: storage.Claims{
			UserID:        "2",
			Username:      "john",
			Email:         "john.doe@example.com",
			EmailVerified: true,
			Groups:        []string{"a", "b"},
		},
		ConnectorData: []byte(`{"some":"data"}`),
	}

	if err := s.CreateRefresh(ctx, refresh2); err != nil {
		t.Fatalf("create second refresh token: %v", err)
	}

	getAndCompare(id2, refresh2)

	updatedAt := time.Now().UTC().Round(time.Millisecond)

	updater := func(r storage.RefreshToken) (storage.RefreshToken, error) {
		r.Token = "spam"
		r.LastUsed = updatedAt
		return r, nil
	}
	if err := s.UpdateRefreshToken(ctx, id, updater); err != nil {
		t.Errorf("failed to update refresh token: %v", err)
	}
	refresh.Token = "spam"
	refresh.LastUsed = updatedAt
	getAndCompare(id, refresh)

	// Ensure that updating the first token doesn't impact the second. Issue #847.
	getAndCompare(id2, refresh2)

	if err := s.DeleteRefresh(ctx, id); err != nil {
		t.Fatalf("failed to delete refresh request: %v", err)
	}

	if err := s.DeleteRefresh(ctx, id2); err != nil {
		t.Fatalf("failed to delete refresh request: %v", err)
	}

	_, err = s.GetRefresh(ctx, id)
	mustBeErrNotFound(t, "refresh token", err)
}

type byEmail []storage.Password

func (n byEmail) Len() int           { return len(n) }
func (n byEmail) Less(i, j int) bool { return n[i].Email < n[j].Email }
func (n byEmail) Swap(i, j int)      { n[i], n[j] = n[j], n[i] }

func boolPtr(v bool) *bool {
	return &v
}

func testPasswordCRUD(t *testing.T, s storage.Storage) {
	ctx := t.Context()
	// Use bcrypt.MinCost to keep the tests short.
	passwordHash1, err := bcrypt.GenerateFromPassword([]byte("secret"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}

	password1 := storage.Password{
		Email:             "jane@example.com",
		Hash:              passwordHash1,
		Username:          "jane",
		Name:              "Jane Doe",
		PreferredUsername: "jane-public",
		EmailVerified:     boolPtr(true),
		UserID:            "foobar",
		Groups:            []string{"team-a", "team-a/admins"},
	}
	if err := s.CreatePassword(ctx, password1); err != nil {
		t.Fatalf("create password token: %v", err)
	}

	// Attempt to create same Password twice.
	err = s.CreatePassword(ctx, password1)
	mustBeErrAlreadyExists(t, "password", err)

	passwordHash2, err := bcrypt.GenerateFromPassword([]byte("password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}

	password2 := storage.Password{
		Email:             "john@example.com",
		Hash:              passwordHash2,
		Username:          "john",
		Name:              "John Smith",
		PreferredUsername: "john-public",
		EmailVerified:     boolPtr(false),
		UserID:            "barfoo",
		Groups:            []string{"team-b"},
	}
	if err := s.CreatePassword(ctx, password2); err != nil {
		t.Fatalf("create password token: %v", err)
	}

	getAndCompare := func(id string, want storage.Password) {
		gr, err := s.GetPassword(ctx, id)
		if err != nil {
			t.Errorf("get password %q: %v", id, err)
			return
		}
		if diff := pretty.Compare(want, gr); diff != "" {
			t.Errorf("password retrieved from storage did not match: %s", diff)
		}
	}

	getAndCompare("jane@example.com", password1)
	getAndCompare("JANE@example.com", password1) // Emails should be case insensitive

	if err := s.UpdatePassword(ctx, password1.Email, func(old storage.Password) (storage.Password, error) {
		old.Username = "jane doe"
		return old, nil
	}); err != nil {
		t.Fatalf("failed to update auth request: %v", err)
	}

	password1.Username = "jane doe"
	getAndCompare("jane@example.com", password1)

	passwordList := []storage.Password{password1, password2}

	listAndCompare := func(want []storage.Password) {
		passwords, err := s.ListPasswords(ctx)
		if err != nil {
			t.Errorf("list password: %v", err)
			return
		}
		sort.Sort(byEmail(want))
		sort.Sort(byEmail(passwords))
		if diff := pretty.Compare(want, passwords); diff != "" {
			t.Errorf("password list retrieved from storage did not match: %s", diff)
		}
	}

	listAndCompare(passwordList)

	if err := s.DeletePassword(ctx, password1.Email); err != nil {
		t.Fatalf("failed to delete password: %v", err)
	}

	if err := s.DeletePassword(ctx, password2.Email); err != nil {
		t.Fatalf("failed to delete password: %v", err)
	}

	_, err = s.GetPassword(ctx, password1.Email)
	mustBeErrNotFound(t, "password", err)
}

func testPasswordUniqueUserID(t *testing.T, s storage.Storage) {
	ctx := t.Context()
	passwordHash, err := bcrypt.GenerateFromPassword([]byte("secret"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}

	jane := storage.Password{Email: "jane@example.com", Hash: passwordHash, Username: "jane", UserID: "jane-id"}
	john := storage.Password{Email: "john@example.com", Hash: passwordHash, Username: "john", UserID: "john-id"}
	for _, p := range []storage.Password{jane, john} {
		if err := s.CreatePassword(ctx, p); err != nil {
			t.Fatalf("create password %s: %v", p.Email, err)
		}
	}

	// Another email with the user ID of jane.
	impostor := storage.Password{Email: "impostor@example.com", Hash: passwordHash, Username: "impostor", UserID: jane.UserID}
	if err := s.CreatePassword(ctx, impostor); !errors.Is(err, storage.ErrUserIDInUse) {
		t.Fatalf("create password with a user ID in use: expected storage.ErrUserIDInUse, got %v", err)
	}
	_, err = s.GetPassword(ctx, impostor.Email)
	mustBeErrNotFound(t, "password", err)

	// Creating the same email twice is still reported as ErrAlreadyExists.
	err = s.CreatePassword(ctx, jane)
	mustBeErrAlreadyExists(t, "password", err)

	// Changing the user ID of john to the one of jane fails and keeps john's.
	err = s.UpdatePassword(ctx, john.Email, func(old storage.Password) (storage.Password, error) {
		old.UserID = jane.UserID
		return old, nil
	})
	if !errors.Is(err, storage.ErrUserIDInUse) {
		t.Fatalf("update password to a user ID in use: expected storage.ErrUserIDInUse, got %v", err)
	}
	got, err := s.GetPassword(ctx, john.Email)
	if err != nil {
		t.Fatalf("get password %s: %v", john.Email, err)
	}
	if got.UserID != john.UserID {
		t.Fatalf("expected user ID of %s to stay %q, got %q", john.Email, john.UserID, got.UserID)
	}

	// Updates that keep the user ID, or move to a free one, still work.
	if err := s.UpdatePassword(ctx, jane.Email, func(old storage.Password) (storage.Password, error) {
		old.Username = "jane doe"
		return old, nil
	}); err != nil {
		t.Fatalf("update password without changing the user ID: %v", err)
	}
	if err := s.UpdatePassword(ctx, john.Email, func(old storage.Password) (storage.Password, error) {
		old.UserID = "john-new-id"
		return old, nil
	}); err != nil {
		t.Fatalf("update password to a free user ID: %v", err)
	}

	// Once jane is deleted, her user ID is free again.
	if err := s.DeletePassword(ctx, jane.Email); err != nil {
		t.Fatalf("delete password: %v", err)
	}
	if err := s.CreatePassword(ctx, impostor); err != nil {
		t.Fatalf("create password with a freed user ID: %v", err)
	}
}

func testPasswordConcurrentCreateSameUserID(t *testing.T, s storage.Storage) {
	ctx := t.Context()
	passwordHash, err := bcrypt.GenerateFromPassword([]byte("secret"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}

	const n = 10
	const userID = "shared-id"
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		succeeded []string
	)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			email := fmt.Sprintf("user%d@example.com", i)
			err := s.CreatePassword(ctx, storage.Password{
				Email:    email,
				Hash:     passwordHash,
				Username: fmt.Sprintf("user%d", i),
				UserID:   userID,
			})
			// The losers may see ErrUserIDInUse or a backend specific
			// conflict error, such as a serialization failure.
			if err == nil {
				mu.Lock()
				succeeded = append(succeeded, email)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	// Backends with transactions let exactly one create win. Kubernetes has
	// none and may reject all of them, so only require that at most one won.
	if len(succeeded) > 1 {
		t.Fatalf("expected at most one password with user ID %q to be created, got %d: %v", userID, len(succeeded), succeeded)
	}

	passwords, err := s.ListPasswords(ctx)
	if err != nil {
		t.Fatalf("list passwords: %v", err)
	}
	var stored []string
	for _, p := range passwords {
		if p.UserID == userID {
			stored = append(stored, p.Email)
		}
	}
	if len(stored) != len(succeeded) {
		t.Fatalf("expected the stored passwords with user ID %q to be %v, got %v", userID, succeeded, stored)
	}
}

// testPasswordConcurrentUpdateAndCreate moves a password to a new user ID while
// other passwords are created with both its old and its new user ID. Whichever
// writes win, no two passwords may end up with the same user ID.
func testPasswordConcurrentUpdateAndCreate(t *testing.T, s storage.Storage) {
	ctx := t.Context()
	passwordHash, err := bcrypt.GenerateFromPassword([]byte("secret"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}

	for round := range 5 {
		oldID := fmt.Sprintf("old-id-%d", round)
		newID := fmt.Sprintf("new-id-%d", round)
		moving := fmt.Sprintf("moving%d@example.com", round)
		if err := s.CreatePassword(ctx, storage.Password{Email: moving, Hash: passwordHash, Username: "moving", UserID: oldID}); err != nil {
			t.Fatalf("create password %s: %v", moving, err)
		}

		var wg sync.WaitGroup
		wg.Go(func() {
			// Errors are expected when a create wins the new user ID.
			_ = s.UpdatePassword(ctx, moving, func(old storage.Password) (storage.Password, error) {
				old.UserID = newID
				return old, nil
			})
		})
		for i := range 4 {
			wg.Go(func() {
				userID := oldID
				if i%2 == 1 {
					userID = newID
				}
				email := fmt.Sprintf("other%d-%d@example.com", round, i)
				_ = s.CreatePassword(ctx, storage.Password{Email: email, Hash: passwordHash, Username: "other", UserID: userID})
			})
		}
		wg.Wait()
	}

	passwords, err := s.ListPasswords(ctx)
	if err != nil {
		t.Fatalf("list passwords: %v", err)
	}
	owners := make(map[string]string)
	for _, p := range passwords {
		if other, ok := owners[p.UserID]; ok {
			t.Fatalf("passwords %s and %s share user ID %q", other, p.Email, p.UserID)
		}
		owners[p.UserID] = p.Email
	}
}

func testOfflineSessionCRUD(t *testing.T, s storage.Storage) {
	ctx := t.Context()
	userID1 := storage.NewID()
	session1 := storage.OfflineSessions{
		UserID:        userID1,
		ConnID:        "Conn1",
		Refresh:       make(map[string]*storage.RefreshTokenRef),
		ConnectorData: []byte(`{"some":"data"}`),
	}

	// Creating an OfflineSession with an empty Refresh list to ensure that
	// an empty map is translated as expected by the storage.
	if err := s.CreateOfflineSessions(ctx, session1); err != nil {
		t.Fatalf("create offline session with UserID = %s: %v", session1.UserID, err)
	}

	// Attempt to create same OfflineSession twice.
	err := s.CreateOfflineSessions(ctx, session1)
	mustBeErrAlreadyExists(t, "offline session", err)

	userID2 := storage.NewID()
	session2 := storage.OfflineSessions{
		UserID:        userID2,
		ConnID:        "Conn2",
		Refresh:       make(map[string]*storage.RefreshTokenRef),
		ConnectorData: []byte(`{"some":"data"}`),
	}

	if err := s.CreateOfflineSessions(ctx, session2); err != nil {
		t.Fatalf("create offline session with UserID = %s: %v", session2.UserID, err)
	}

	getAndCompare := func(userID string, connID string, want storage.OfflineSessions) {
		gr, err := s.GetOfflineSessions(ctx, userID, connID)
		if err != nil {
			t.Errorf("get offline session: %v", err)
			return
		}
		if diff := pretty.Compare(want, gr); diff != "" {
			t.Errorf("offline session retrieved from storage did not match: %s", diff)
		}
	}

	getAndCompare(userID1, "Conn1", session1)

	id := storage.NewID()
	tokenRef := storage.RefreshTokenRef{
		ID:        id,
		ClientID:  "client_id",
		CreatedAt: time.Now().UTC().Round(time.Millisecond),
		LastUsed:  time.Now().UTC().Round(time.Millisecond),
	}
	session1.Refresh[tokenRef.ClientID] = &tokenRef

	if err := s.UpdateOfflineSessions(ctx, session1.UserID, session1.ConnID, func(old storage.OfflineSessions) (storage.OfflineSessions, error) {
		old.Refresh[tokenRef.ClientID] = &tokenRef
		return old, nil
	}); err != nil {
		t.Fatalf("failed to update offline session: %v", err)
	}

	getAndCompare(userID1, "Conn1", session1)

	if err := s.DeleteOfflineSessions(ctx, session1.UserID, session1.ConnID); err != nil {
		t.Fatalf("failed to delete offline session: %v", err)
	}

	if err := s.DeleteOfflineSessions(ctx, session2.UserID, session2.ConnID); err != nil {
		t.Fatalf("failed to delete offline session: %v", err)
	}

	_, err = s.GetOfflineSessions(ctx, session1.UserID, session1.ConnID)
	mustBeErrNotFound(t, "offline session", err)
}

func testConnectorCRUD(t *testing.T, s storage.Storage) {
	ctx := t.Context()
	id1 := storage.NewID()
	config1 := []byte(`{"issuer": "https://accounts.google.com"}`)
	c1 := storage.Connector{
		ID:         id1,
		Type:       "Default",
		Name:       "Default",
		Config:     config1,
		GrantTypes: []string{"authorization_code", "refresh_token"},
	}

	if err := s.CreateConnector(ctx, c1); err != nil {
		t.Fatalf("create connector with ID = %s: %v", c1.ID, err)
	}

	// Attempt to create same Connector twice.
	err := s.CreateConnector(ctx, c1)
	mustBeErrAlreadyExists(t, "connector", err)

	id2 := storage.NewID()
	config2 := []byte(`{"redirectURI": "http://127.0.0.1:5556/dex/callback"}`)
	c2 := storage.Connector{
		ID:     id2,
		Type:   "Mock",
		Name:   "Mock",
		Config: config2,
		Expiry: &storage.ConnectorExpiry{
			IDTokens: "5m",
			RefreshTokens: &storage.ConnectorRefreshExpiry{
				DisableRotation:  boolPtr(true),
				AbsoluteLifetime: "24h",
			},
		},
	}

	if err := s.CreateConnector(ctx, c2); err != nil {
		t.Fatalf("create connector with ID = %s: %v", c2.ID, err)
	}

	getAndCompare := func(id string, want storage.Connector) {
		gr, err := s.GetConnector(ctx, id)
		if err != nil {
			t.Errorf("get connector: %v", err)
			return
		}
		// ignore resource version comparison
		gr.ResourceVersion = ""
		if diff := pretty.Compare(want, gr); diff != "" {
			t.Errorf("connector retrieved from storage did not match: %s", diff)
		}
	}

	getAndCompare(id1, c1)

	if err := s.UpdateConnector(ctx, c1.ID, func(old storage.Connector) (storage.Connector, error) {
		old.Type = "oidc"
		old.GrantTypes = []string{"urn:ietf:params:oauth:grant-type:token-exchange"}
		old.Expiry = &storage.ConnectorExpiry{IDTokens: "10m"}
		return old, nil
	}); err != nil {
		t.Fatalf("failed to update Connector: %v", err)
	}

	c1.Type = "oidc"
	c1.GrantTypes = []string{"urn:ietf:params:oauth:grant-type:token-exchange"}
	c1.Expiry = &storage.ConnectorExpiry{IDTokens: "10m"}
	getAndCompare(id1, c1)

	// Roundtrip clearing the expiry override.
	if err := s.UpdateConnector(ctx, c1.ID, func(old storage.Connector) (storage.Connector, error) {
		old.Expiry = nil
		return old, nil
	}); err != nil {
		t.Fatalf("failed to clear connector expiry: %v", err)
	}
	c1.Expiry = nil
	getAndCompare(id1, c1)

	connectorList := []storage.Connector{c1, c2}
	listAndCompare := func(want []storage.Connector) {
		connectors, err := s.ListConnectors(ctx)
		if err != nil {
			t.Errorf("list connectors: %v", err)
			return
		}
		// ignore resource version comparison
		for i := range connectors {
			connectors[i].ResourceVersion = ""
		}
		sort.Slice(connectors, func(i, j int) bool {
			return connectors[i].Name < connectors[j].Name
		})
		if diff := pretty.Compare(want, connectors); diff != "" {
			t.Errorf("connector list retrieved from storage did not match: %s", diff)
		}
	}
	listAndCompare(connectorList)

	if err := s.DeleteConnector(ctx, c1.ID); err != nil {
		t.Fatalf("failed to delete connector: %v", err)
	}

	if err := s.DeleteConnector(ctx, c2.ID); err != nil {
		t.Fatalf("failed to delete connector: %v", err)
	}

	_, err = s.GetConnector(ctx, c1.ID)
	mustBeErrNotFound(t, "connector", err)
}

func testKeysCRUD(t *testing.T, s storage.Storage) {
	ctx := t.Context()

	// Postgres isn't as accurate with nano seconds as we'd like
	n := time.Now().UTC().Round(time.Second)

	mldsaKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	require.NoError(t, err)
	mldsaPriv := &jose.JSONWebKey{Key: mldsaKey, KeyID: "mldsa", Algorithm: string(jose.MLDSA65), Use: "sig"}
	mldsaPub := &jose.JSONWebKey{Key: mldsaKey.PublicKey(), KeyID: "mldsa", Algorithm: string(jose.MLDSA65), Use: "sig"}

	tests := []struct {
		name string
		keys storage.Keys
	}{
		{
			name: "rsa signing key",
			keys: storage.Keys{
				SigningKey:    jsonWebKeys[0].Private,
				SigningKeyPub: jsonWebKeys[0].Public,
				NextRotation:  n,
			},
		},
		{
			name: "es256 signing key",
			keys: storage.Keys{
				SigningKey:    jsonWebKeys[5].Private,
				SigningKeyPub: jsonWebKeys[5].Public,
				NextRotation:  n.Add(time.Hour),
			},
		},
		{
			name: "ml-dsa signing key",
			keys: storage.Keys{
				SigningKey:    mldsaPriv,
				SigningKeyPub: mldsaPub,
				NextRotation:  n.Add(time.Hour),
				VerificationKeys: []storage.VerificationKey{
					{
						PublicKey: jsonWebKeys[5].Public,
						Expiry:    n.Add(2 * time.Hour),
					},
				},
			},
		},
		{
			name: "mixed verification key algorithms",
			keys: storage.Keys{
				SigningKey:    jsonWebKeys[6].Private,
				SigningKeyPub: jsonWebKeys[6].Public,
				NextRotation:  n.Add(2 * time.Hour),
				VerificationKeys: []storage.VerificationKey{
					{
						PublicKey: jsonWebKeys[1].Public,
						Expiry:    n.Add(3 * time.Hour),
					},
					{
						PublicKey: jsonWebKeys[5].Public,
						Expiry:    n.Add(4 * time.Hour),
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := s.UpdateKeys(ctx, func(oldKeys storage.Keys) (storage.Keys, error) {
				return tt.keys, nil
			})
			require.NoError(t, err)

			got, err := s.GetKeys(ctx)
			require.NoError(t, err)

			got.NextRotation = got.NextRotation.UTC()
			if diff := pretty.Compare(tt.keys, got); diff != "" {
				t.Fatalf("got keys did not equal expected: %s", diff)
			}

			requireSigningKeyRoundTripUsable(t, got)
		})
	}
}

// testGCDue checks GCResult.Due: the expiry of the GCDueCount-th earliest auth
// request left after a garbage collection, or zero when fewer are left.
func testGCDue(t *testing.T, s storage.Storage) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)

	createAuthRequest := func(expiry time.Time) {
		t.Helper()
		a := storage.AuthRequest{
			ID:            storage.NewID(),
			ClientID:      "foobar",
			ResponseTypes: []string{"code"},
			Scopes:        []string{"openid"},
			RedirectURI:   "https://localhost:80/callback",
			Expiry:        expiry,
			AuthTime:      defaultAuthTime,
			HMACKey:       []byte("hmac_key"),
		}
		if err := s.CreateAuthRequest(ctx, a); err != nil {
			t.Fatalf("failed creating auth request: %v", err)
		}
	}

	// One live auth request short of GCDueCount, and expired ones, which do not count.
	for i := range storage.GCDueCount - 1 {
		createAuthRequest(now.Add(time.Duration(i+1) * time.Minute))
	}
	for i := range 5 {
		createAuthRequest(now.Add(-time.Duration(i+1) * time.Minute))
	}

	result, err := s.GarbageCollect(ctx, now)
	if err != nil {
		t.Fatalf("garbage collection failed: %v", err)
	}
	if result.AuthRequests != 5 {
		t.Errorf("expected to garbage collect 5 auth requests, got %d", result.AuthRequests)
	}
	if !result.Due.IsZero() {
		t.Errorf("expected no due time with %d live auth requests, got %v", storage.GCDueCount-1, result.Due)
	}

	// The GCDueCount-th live auth request is the one that expires last.
	last := now.Add(24 * time.Hour)
	createAuthRequest(last)

	result, err = s.GarbageCollect(ctx, now)
	if err != nil {
		t.Fatalf("garbage collection failed: %v", err)
	}
	if !result.Due.Equal(last) {
		t.Errorf("expected due time %v, got %v", last, result.Due)
	}

	// The earliest live auth request, expired now, no longer counts.
	result, err = s.GarbageCollect(ctx, now.Add(90*time.Second))
	if err != nil {
		t.Fatalf("garbage collection failed: %v", err)
	}
	if result.AuthRequests != 1 {
		t.Errorf("expected to garbage collect 1 auth request, got %d", result.AuthRequests)
	}
	if !result.Due.IsZero() {
		t.Errorf("expected no due time after the collection, got %v", result.Due)
	}
}

func testGC(t *testing.T, s storage.Storage) {
	ctx := t.Context()
	est, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	pst, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}

	expiry := time.Now().In(est)
	c := storage.AuthCode{
		ID:            storage.NewID(),
		ClientID:      "foobar",
		RedirectURI:   "https://localhost:80/callback",
		Nonce:         "foobar",
		Scopes:        []string{"openid", "email"},
		Expiry:        expiry,
		AuthTime:      defaultAuthTime,
		ConnectorID:   "ldap",
		ConnectorData: []byte(`{"some":"data"}`),
		Claims: storage.Claims{
			UserID:        "1",
			Username:      "jane",
			Email:         "jane.doe@example.com",
			EmailVerified: true,
			Groups:        []string{"a", "b"},
		},
	}

	if err := s.CreateAuthCode(ctx, c); err != nil {
		t.Fatalf("failed creating auth code: %v", err)
	}

	for _, tz := range []*time.Location{time.UTC, est, pst} {
		result, err := s.GarbageCollect(ctx, expiry.Add(-time.Hour).In(tz))
		if err != nil {
			t.Errorf("garbage collection failed: %v", err)
		} else if result.AuthCodes != 0 || result.AuthRequests != 0 {
			t.Errorf("expected no garbage collection results, got %#v", result)
		}
		if _, err := s.GetAuthCode(ctx, c.ID); err != nil {
			t.Errorf("expected to be able to get auth code after GC: %v", err)
		}
	}

	if r, err := s.GarbageCollect(ctx, expiry.Add(time.Hour)); err != nil {
		t.Errorf("garbage collection failed: %v", err)
	} else if r.AuthCodes != 1 {
		t.Errorf("expected to garbage collect 1 objects, got %d", r.AuthCodes)
	}

	if _, err := s.GetAuthCode(ctx, c.ID); err == nil {
		t.Errorf("expected auth code to be GC'd")
	} else if err != storage.ErrNotFound {
		t.Errorf("expected storage.ErrNotFound, got %v", err)
	}

	a := storage.AuthRequest{
		ID:                  storage.NewID(),
		ClientID:            "foobar",
		ResponseTypes:       []string{"code"},
		Scopes:              []string{"openid", "email"},
		RedirectURI:         "https://localhost:80/callback",
		Nonce:               "foo",
		State:               "bar",
		ForceApprovalPrompt: true,
		LoggedIn:            true,
		Expiry:              expiry,
		AuthTime:            defaultAuthTime,
		ConnectorID:         "ldap",
		ConnectorData:       []byte(`{"some":"data"}`),
		Claims: storage.Claims{
			UserID:        "1",
			Username:      "jane",
			Email:         "jane.doe@example.com",
			EmailVerified: true,
			Groups:        []string{"a", "b"},
		},
		HMACKey: []byte("hmac_key"),
	}

	if err := s.CreateAuthRequest(ctx, a); err != nil {
		t.Fatalf("failed creating auth request: %v", err)
	}

	for _, tz := range []*time.Location{time.UTC, est, pst} {
		result, err := s.GarbageCollect(ctx, expiry.Add(-time.Hour).In(tz))
		if err != nil {
			t.Errorf("garbage collection failed: %v", err)
		} else if result.AuthCodes != 0 || result.AuthRequests != 0 {
			t.Errorf("expected no garbage collection results, got %#v", result)
		}
		if _, err := s.GetAuthRequest(ctx, a.ID); err != nil {
			t.Errorf("expected to be able to get auth request after GC: %v", err)
		}
	}

	if r, err := s.GarbageCollect(ctx, expiry.Add(time.Hour)); err != nil {
		t.Errorf("garbage collection failed: %v", err)
	} else if r.AuthRequests != 1 {
		t.Errorf("expected to garbage collect 1 objects, got %d", r.AuthRequests)
	}

	if _, err := s.GetAuthRequest(ctx, a.ID); err == nil {
		t.Errorf("expected auth request to be GC'd")
	} else if err != storage.ErrNotFound {
		t.Errorf("expected storage.ErrNotFound, got %v", err)
	}

	d := storage.DeviceRequest{
		UserCode:     storage.NewUserCode(),
		DeviceCode:   storage.NewID(),
		ClientID:     "client1",
		ClientSecret: "secret1",
		Scopes:       []string{"openid", "email"},
		Expiry:       expiry,
	}

	if err := s.CreateDeviceRequest(ctx, d); err != nil {
		t.Fatalf("failed creating device request: %v", err)
	}

	for _, tz := range []*time.Location{time.UTC, est, pst} {
		result, err := s.GarbageCollect(ctx, expiry.Add(-time.Hour).In(tz))
		if err != nil {
			t.Errorf("garbage collection failed: %v", err)
		} else if result.DeviceRequests != 0 {
			t.Errorf("expected no device garbage collection results, got %#v", result)
		}
		if _, err := s.GetDeviceRequest(ctx, d.UserCode); err != nil {
			t.Errorf("expected to be able to get auth request after GC: %v", err)
		}
	}
	if r, err := s.GarbageCollect(ctx, expiry.Add(time.Hour)); err != nil {
		t.Errorf("garbage collection failed: %v", err)
	} else if r.DeviceRequests != 1 {
		t.Errorf("expected to garbage collect 1 device request, got %d", r.DeviceRequests)
	}

	if _, err := s.GetDeviceRequest(ctx, d.UserCode); err == nil {
		t.Errorf("expected device request to be GC'd")
	} else if err != storage.ErrNotFound {
		t.Errorf("expected storage.ErrNotFound, got %v", err)
	}

	dt := storage.DeviceToken{
		DeviceCode:          storage.NewID(),
		Status:              "pending",
		Token:               "foo",
		Expiry:              expiry,
		LastRequestTime:     time.Now(),
		PollIntervalSeconds: 0,
		PKCE: storage.PKCE{
			CodeChallenge:       "challenge",
			CodeChallengeMethod: "S256",
		},
	}

	if err := s.CreateDeviceToken(ctx, dt); err != nil {
		t.Fatalf("failed creating device token: %v", err)
	}

	for _, tz := range []*time.Location{time.UTC, est, pst} {
		result, err := s.GarbageCollect(ctx, expiry.Add(-time.Hour).In(tz))
		if err != nil {
			t.Errorf("garbage collection failed: %v", err)
		} else if result.DeviceTokens != 0 {
			t.Errorf("expected no device token garbage collection results, got %#v", result)
		}
		if _, err := s.GetDeviceToken(ctx, dt.DeviceCode); err != nil {
			t.Errorf("expected to be able to get device token after GC: %v", err)
		}
	}
	if r, err := s.GarbageCollect(ctx, expiry.Add(time.Hour)); err != nil {
		t.Errorf("garbage collection failed: %v", err)
	} else if r.DeviceTokens != 1 {
		t.Errorf("expected to garbage collect 1 device token, got %d", r.DeviceTokens)
	}

	if _, err := s.GetDeviceToken(ctx, dt.DeviceCode); err == nil {
		t.Errorf("expected device token to be GC'd")
	} else if err != storage.ErrNotFound {
		t.Errorf("expected storage.ErrNotFound, got %v", err)
	}

	// Test auth session GC.
	authSession := storage.AuthSession{
		ID:          storage.NewID(),
		Secret:      storage.NewID(),
		UserID:      "gc-user",
		ConnectorID: "gc-conn",
		ClientStates: map[string]*storage.ClientAuthState{
			"client1": {AuthenticatedAt: expiry, LastActivity: expiry},
		},
		CreatedAt:      expiry.Add(-time.Hour),
		LastActivity:   expiry.Add(-time.Hour),
		AbsoluteExpiry: expiry,
		IdleExpiry:     expiry,
	}

	if err := s.CreateAuthSession(ctx, authSession); err != nil {
		t.Fatalf("failed creating auth session: %v", err)
	}

	// GC before expiry should not delete.
	for _, tz := range []*time.Location{time.UTC, est, pst} {
		result, err := s.GarbageCollect(ctx, expiry.Add(-time.Hour).In(tz))
		if err != nil {
			t.Errorf("garbage collection failed: %v", err)
		} else if result.AuthSessions != 0 {
			t.Errorf("expected no auth session garbage collection results, got %#v", result)
		}
		if _, err := s.GetAuthSession(ctx, authSession.ID); err != nil {
			t.Errorf("expected to be able to get auth session after GC: %v", err)
		}
	}

	// GC after expiry should delete.
	if r, err := s.GarbageCollect(ctx, expiry.Add(time.Hour)); err != nil {
		t.Errorf("garbage collection failed: %v", err)
	} else if r.AuthSessions != 1 {
		t.Errorf("expected to garbage collect 1 auth session, got %d", r.AuthSessions)
	}

	if _, err := s.GetAuthSession(ctx, authSession.ID); err == nil {
		t.Errorf("expected auth session to be GC'd")
	} else if err != storage.ErrNotFound {
		t.Errorf("expected storage.ErrNotFound, got %v", err)
	}

	// Test auth session GC: absolute expired, idle still valid.
	absExpiredSession := storage.AuthSession{
		ID:          storage.NewID(),
		Secret:      storage.NewID(),
		UserID:      "gc-abs-expired",
		ConnectorID: "gc-conn",
		ClientStates: map[string]*storage.ClientAuthState{
			"client1": {AuthenticatedAt: expiry, LastActivity: expiry},
		},
		CreatedAt:      expiry.Add(-25 * time.Hour),
		LastActivity:   expiry.Add(-time.Minute),
		AbsoluteExpiry: expiry.Add(-time.Hour), // expired
		IdleExpiry:     expiry.Add(time.Hour),  // still valid
	}
	if err := s.CreateAuthSession(ctx, absExpiredSession); err != nil {
		t.Fatalf("failed creating abs-expired auth session: %v", err)
	}
	if r, err := s.GarbageCollect(ctx, expiry); err != nil {
		t.Errorf("garbage collection failed: %v", err)
	} else if r.AuthSessions != 1 {
		t.Errorf("expected to garbage collect 1 auth session (absolute expired), got %d", r.AuthSessions)
	}
	if _, err := s.GetAuthSession(ctx, absExpiredSession.ID); err == nil {
		t.Errorf("expected abs-expired auth session to be GC'd")
	}

	// Test auth session GC: absolute still valid, idle expired.
	idleExpiredSession := storage.AuthSession{
		ID:          storage.NewID(),
		Secret:      storage.NewID(),
		UserID:      "gc-idle-expired",
		ConnectorID: "gc-conn",
		ClientStates: map[string]*storage.ClientAuthState{
			"client1": {AuthenticatedAt: expiry, LastActivity: expiry},
		},
		CreatedAt:      expiry.Add(-time.Hour),
		LastActivity:   expiry.Add(-2 * time.Hour),
		AbsoluteExpiry: expiry.Add(23 * time.Hour), // still valid
		IdleExpiry:     expiry.Add(-time.Hour),     // expired
	}
	if err := s.CreateAuthSession(ctx, idleExpiredSession); err != nil {
		t.Fatalf("failed creating idle-expired auth session: %v", err)
	}
	if r, err := s.GarbageCollect(ctx, expiry); err != nil {
		t.Errorf("garbage collection failed: %v", err)
	} else if r.AuthSessions != 1 {
		t.Errorf("expected to garbage collect 1 auth session (idle expired), got %d", r.AuthSessions)
	}
	if _, err := s.GetAuthSession(ctx, idleExpiredSession.ID); err == nil {
		t.Errorf("expected idle-expired auth session to be GC'd")
	}
}

// testTimezones tests that backends either fully support timezones or
// do the correct standardization.
func testTimezones(t *testing.T, s storage.Storage) {
	ctx := t.Context()
	est, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	// Create an expiry with timezone info. Only expect backends to be
	// accurate to the millisecond
	expiry := time.Now().In(est).Round(time.Millisecond)

	c := storage.AuthCode{
		ID:            storage.NewID(),
		ClientID:      "foobar",
		RedirectURI:   "https://localhost:80/callback",
		Nonce:         "foobar",
		Scopes:        []string{"openid", "email"},
		Expiry:        expiry,
		AuthTime:      defaultAuthTime,
		ConnectorID:   "ldap",
		ConnectorData: []byte(`{"some":"data"}`),
		Claims: storage.Claims{
			UserID:        "1",
			Username:      "jane",
			Email:         "jane.doe@example.com",
			EmailVerified: true,
			Groups:        []string{"a", "b"},
		},
	}
	if err := s.CreateAuthCode(ctx, c); err != nil {
		t.Fatalf("failed creating auth code: %v", err)
	}
	got, err := s.GetAuthCode(ctx, c.ID)
	if err != nil {
		t.Fatalf("failed to get auth code: %v", err)
	}

	// Ensure that if the resulting time is converted to the same
	// timezone, it's the same value. We DO NOT expect timezones
	// to be preserved.
	gotTime := got.Expiry.In(est)
	wantTime := expiry
	if !gotTime.Equal(wantTime) {
		t.Fatalf("expected expiry %v got %v", wantTime, gotTime)
	}
}

func testDeviceRequestCRUD(t *testing.T, s storage.Storage) {
	ctx := t.Context()
	d1 := storage.DeviceRequest{
		UserCode:     storage.NewUserCode(),
		DeviceCode:   storage.NewID(),
		ClientID:     "client1",
		ClientSecret: "secret1",
		Scopes:       []string{"openid", "email"},
		Expiry:       neverExpire.Round(time.Second),
	}

	if err := s.CreateDeviceRequest(ctx, d1); err != nil {
		t.Fatalf("failed creating device request: %v", err)
	}

	// Attempt to create same DeviceRequest twice.
	err := s.CreateDeviceRequest(ctx, d1)
	mustBeErrAlreadyExists(t, "device request", err)

	got, err := s.GetDeviceRequest(ctx, d1.UserCode)
	if err != nil {
		t.Fatalf("failed to get device request: %v", err)
	}

	// Storage backends are not expected to preserve the time.Location of the
	// stored value, only the instant. Postgres, for example, returns the
	// expiry in a loaded "Etc/UTC" location rather than the time.UTC
	// singleton, which makes reflect.DeepEqual (used by require.Equal)
	// report a difference even though the two times are the same instant.
	// Normalize to UTC before comparing, matching the other CRUD tests.
	got.Expiry = got.Expiry.UTC()

	require.Equal(t, d1, got)

	// No manual deletes for device requests, will be handled by garbage collection routines
	// see testGC
}

func testDeviceTokenCRUD(t *testing.T, s storage.Storage) {
	ctx := t.Context()
	codeChallenge := storage.PKCE{
		CodeChallenge:       "code_challenge_test",
		CodeChallengeMethod: "plain",
	}

	// Create a Token
	d1 := storage.DeviceToken{
		DeviceCode:          storage.NewID(),
		Status:              "pending",
		Token:               storage.NewID(),
		Expiry:              neverExpire,
		LastRequestTime:     time.Now(),
		PollIntervalSeconds: 0,
		PKCE:                codeChallenge,
	}

	if err := s.CreateDeviceToken(ctx, d1); err != nil {
		t.Fatalf("failed creating device token: %v", err)
	}

	// Attempt to create same Device Token twice.
	err := s.CreateDeviceToken(ctx, d1)
	mustBeErrAlreadyExists(t, "device token", err)

	// Update the device token, simulate a redemption
	if err := s.UpdateDeviceToken(ctx, d1.DeviceCode, func(old storage.DeviceToken) (storage.DeviceToken, error) {
		old.Token = "token data"
		old.Status = "complete"
		return old, nil
	}); err != nil {
		t.Fatalf("failed to update device token: %v", err)
	}

	// Retrieve the device token
	got, err := s.GetDeviceToken(ctx, d1.DeviceCode)
	if err != nil {
		t.Fatalf("failed to get device token: %v", err)
	}

	// Validate expected result set
	if got.Status != "complete" {
		t.Fatalf("update failed, wanted token status=%v got %v", "complete", got.Status)
	}
	if got.Token != "token data" {
		t.Fatalf("update failed, wanted token %v got %v", "token data", got.Token)
	}
	if !reflect.DeepEqual(got.PKCE, codeChallenge) {
		t.Fatalf("storage does not support PKCE, wanted challenge=%#v got %#v", codeChallenge, got.PKCE)
	}

	// Delete is the atomic single-use gate the device_code grant redeems through,
	// so deleting the token once must succeed and a second delete of the same code
	// must report it already gone. That ErrNotFound is what lets a concurrent loser
	// be told the code is spent rather than handed the token a second time.
	if err := s.DeleteDeviceToken(ctx, d1.DeviceCode); err != nil {
		t.Fatalf("failed to delete device token: %v", err)
	}
	err = s.DeleteDeviceToken(ctx, d1.DeviceCode)
	mustBeErrNotFound(t, "device token", err)

	_, err = s.GetDeviceToken(ctx, d1.DeviceCode)
	mustBeErrNotFound(t, "device token", err)
}

func testUserIdentityCRUD(t *testing.T, s storage.Storage) {
	ctx := t.Context()

	now := time.Now().UTC().Round(time.Millisecond)

	u1 := storage.UserIdentity{
		UserID:      "user1",
		ConnectorID: "conn1",
		Claims: storage.Claims{
			UserID:        "user1",
			Username:      "jane",
			Email:         "jane@example.com",
			EmailVerified: true,
			Groups:        []string{"a", "b"},
		},
		Consents:     make(map[string][]string),
		CreatedAt:    now,
		LastLogin:    now,
		BlockedUntil: time.Unix(0, 0).UTC(),
	}

	// Create with empty Consents map.
	if err := s.CreateUserIdentity(ctx, u1); err != nil {
		t.Fatalf("create user identity: %v", err)
	}

	// Duplicate create should return ErrAlreadyExists.
	err := s.CreateUserIdentity(ctx, u1)
	mustBeErrAlreadyExists(t, "user identity", err)

	// Get and compare.
	got, err := s.GetUserIdentity(ctx, u1.UserID, u1.ConnectorID)
	if err != nil {
		t.Fatalf("get user identity: %v", err)
	}

	got.CreatedAt = got.CreatedAt.UTC().Round(time.Millisecond)
	got.LastLogin = got.LastLogin.UTC().Round(time.Millisecond)
	got.BlockedUntil = got.BlockedUntil.UTC().Round(time.Millisecond)
	u1.BlockedUntil = u1.BlockedUntil.UTC().Round(time.Millisecond)
	if diff := pretty.Compare(u1, got); diff != "" {
		t.Errorf("user identity retrieved from storage did not match: %s", diff)
	}

	// Update: add consent entry.
	if err := s.UpdateUserIdentity(ctx, u1.UserID, u1.ConnectorID, func(old storage.UserIdentity) (storage.UserIdentity, error) {
		old.Consents["client1"] = []string{"openid", "email"}
		return old, nil
	}); err != nil {
		t.Fatalf("update user identity: %v", err)
	}

	// Get and verify updated consents.
	got, err = s.GetUserIdentity(ctx, u1.UserID, u1.ConnectorID)
	if err != nil {
		t.Fatalf("get user identity after update: %v", err)
	}
	wantConsents := map[string][]string{"client1": {"openid", "email"}}
	if diff := pretty.Compare(wantConsents, got.Consents); diff != "" {
		t.Errorf("user identity consents did not match after update: %s", diff)
	}

	// List and verify.
	identities, err := s.ListUserIdentities(ctx)
	if err != nil {
		t.Fatalf("list user identities: %v", err)
	}
	if len(identities) != 1 {
		t.Fatalf("expected 1 user identity, got %d", len(identities))
	}

	// Delete.
	if err := s.DeleteUserIdentity(ctx, u1.UserID, u1.ConnectorID); err != nil {
		t.Fatalf("delete user identity: %v", err)
	}

	// Get deleted should return ErrNotFound.
	_, err = s.GetUserIdentity(ctx, u1.UserID, u1.ConnectorID)
	mustBeErrNotFound(t, "user identity", err)
}

func testAuthSessionCRUD(t *testing.T, s storage.Storage) {
	ctx := t.Context()

	now := time.Now().UTC().Round(time.Millisecond)

	session := storage.AuthSession{
		ID:            storage.NewID(),
		Secret:        storage.NewID(),
		UserID:        "user1",
		ConnectorID:   "conn1",
		ConnectorData: []byte(`{"nameID":"alice","sessionIndex":"session-1"}`),
		ClientStates: map[string]*storage.ClientAuthState{
			"client1": {
				AuthenticatedAt:   now,
				LastActivity:      now,
				LastTokenIssuedAt: now,
			},
		},
		CreatedAt:      now,
		LastActivity:   now,
		IPAddress:      "192.168.1.1",
		UserAgent:      "TestBrowser/1.0",
		AbsoluteExpiry: now.Add(24 * time.Hour),
		IdleExpiry:     now.Add(1 * time.Hour),
		// A logout in flight: every backend has to carry it, or the upstream
		// logout callback finds nothing to finish.
		LogoutState: &storage.LogoutState{
			PostLogoutRedirectURI: "https://app.example.com/",
			State:                 "opaque",
			ClientID:              "client1",
			ConnectorID:           "conn1",
		},
	}

	// Create.
	if err := s.CreateAuthSession(ctx, session); err != nil {
		t.Fatalf("create auth session: %v", err)
	}

	// Duplicate create should return ErrAlreadyExists.
	err := s.CreateAuthSession(ctx, session)
	mustBeErrAlreadyExists(t, "auth session", err)

	// Get and compare.
	got, err := s.GetAuthSession(ctx, session.ID)
	if err != nil {
		t.Fatalf("get auth session: %v", err)
	}

	got.CreatedAt = got.CreatedAt.UTC().Round(time.Millisecond)
	got.LastActivity = got.LastActivity.UTC().Round(time.Millisecond)
	got.AbsoluteExpiry = got.AbsoluteExpiry.UTC().Round(time.Millisecond)
	got.IdleExpiry = got.IdleExpiry.UTC().Round(time.Millisecond)
	for _, cs := range got.ClientStates {
		cs.AuthenticatedAt = cs.AuthenticatedAt.UTC().Round(time.Millisecond)
		cs.LastActivity = cs.LastActivity.UTC().Round(time.Millisecond)
		cs.LastTokenIssuedAt = cs.LastTokenIssuedAt.UTC().Round(time.Millisecond)
	}
	if diff := pretty.Compare(session, got); diff != "" {
		t.Errorf("auth session retrieved from storage did not match: %s", diff)
	}

	// Update: add a new client state.
	newNow := now.Add(time.Minute)
	if err := s.UpdateAuthSession(ctx, session.ID, func(old storage.AuthSession) (storage.AuthSession, error) {
		old.ClientStates["client2"] = &storage.ClientAuthState{
			AuthenticatedAt: newNow,
			LastActivity:    newNow,
		}
		old.LastActivity = newNow
		old.IdleExpiry = newNow.Add(time.Hour)
		old.ConnectorData = []byte(`{"nameID":"alice","sessionIndex":"session-2"}`)
		return old, nil
	}); err != nil {
		t.Fatalf("update auth session: %v", err)
	}

	// Get and verify update.
	got, err = s.GetAuthSession(ctx, session.ID)
	if err != nil {
		t.Fatalf("get auth session after update: %v", err)
	}
	if len(got.ClientStates) != 2 {
		t.Fatalf("expected 2 client states, got %d", len(got.ClientStates))
	}
	if got.ClientStates["client2"] == nil {
		t.Fatal("expected client2 state to exist")
	}
	if want := `{"nameID":"alice","sessionIndex":"session-2"}`; string(got.ConnectorData) != want {
		t.Errorf("expected connector data %q, got %q", want, got.ConnectorData)
	}
	// The idle timeout has to move with the activity that reset it, or a session
	// never outlives its first one.
	if !got.IdleExpiry.UTC().Round(time.Millisecond).Equal(newNow.Add(time.Hour)) {
		t.Errorf("expected idle expiry %v, got %v", newNow.Add(time.Hour), got.IdleExpiry)
	}

	// List and verify.
	sessions, err := s.ListAuthSessions(ctx)
	if err != nil {
		t.Fatalf("list auth sessions: %v", err)
	}
	if len(sessions) != 1 {
		t.Fatalf("expected 1 auth session, got %d", len(sessions))
	}

	// Delete.
	if err := s.DeleteAuthSession(ctx, session.ID); err != nil {
		t.Fatalf("delete auth session: %v", err)
	}

	// Get deleted should return ErrNotFound.
	_, err = s.GetAuthSession(ctx, session.ID)
	mustBeErrNotFound(t, "auth session", err)
}

// testUnsetAuthTime checks that auth requests and auth codes can be stored
// before the user has authenticated, with a zero AuthTime, and that the value
// reads back as zero. The server creates every auth request this way.
func testUnsetAuthTime(t *testing.T, s storage.Storage) {
	ctx := t.Context()

	req := storage.AuthRequest{
		ID:            storage.NewID(),
		ClientID:      "client1",
		ResponseTypes: []string{"code"},
		Scopes:        []string{"openid"},
		RedirectURI:   "https://localhost:80/callback",
		Nonce:         "foo",
		Expiry:        neverExpire,
		HMACKey:       []byte("hmac_key"),
	}
	if err := s.CreateAuthRequest(ctx, req); err != nil {
		t.Fatalf("failed creating auth request with unset auth time: %v", err)
	}
	gotReq, err := s.GetAuthRequest(ctx, req.ID)
	if err != nil {
		t.Fatalf("failed getting auth request: %v", err)
	}
	if !gotReq.AuthTime.IsZero() {
		t.Errorf("auth request: expected zero auth time, got %v", gotReq.AuthTime)
	}

	// The server updates the request (for example with the chosen connector)
	// before the user authenticates.
	if err := s.UpdateAuthRequest(ctx, req.ID, func(old storage.AuthRequest) (storage.AuthRequest, error) {
		old.ConnectorID = "ldap"
		return old, nil
	}); err != nil {
		t.Fatalf("failed updating auth request with unset auth time: %v", err)
	}
	gotReq, err = s.GetAuthRequest(ctx, req.ID)
	if err != nil {
		t.Fatalf("failed getting auth request: %v", err)
	}
	if !gotReq.AuthTime.IsZero() {
		t.Errorf("updated auth request: expected zero auth time, got %v", gotReq.AuthTime)
	}

	code := storage.AuthCode{
		ID:          storage.NewID(),
		ClientID:    "client1",
		RedirectURI: "https://localhost:80/callback",
		Nonce:       "foo",
		Scopes:      []string{"openid"},
		Expiry:      neverExpire,
		ConnectorID: "ldap",
		Claims: storage.Claims{
			UserID:   "1",
			Username: "jane",
			Email:    "jane.doe@example.com",
		},
	}
	if err := s.CreateAuthCode(ctx, code); err != nil {
		t.Fatalf("failed creating auth code with unset auth time: %v", err)
	}
	gotCode, err := s.GetAuthCode(ctx, code.ID)
	if err != nil {
		t.Fatalf("failed getting auth code: %v", err)
	}
	if !gotCode.AuthTime.IsZero() {
		t.Errorf("auth code: expected zero auth time, got %v", gotCode.AuthTime)
	}
}

// testUnsetBlockedUntil checks that a user identity can be stored with a zero
// BlockedUntil, which is how the server creates every identity, and that a
// block can be set and cleared again.
func testUnsetBlockedUntil(t *testing.T, s storage.Storage) {
	ctx := t.Context()

	now := time.Now().UTC().Round(time.Millisecond)

	// The sql storage keeps the zero time as the Unix epoch on MySQL, so
	// anything up to the epoch counts as unset.
	mustBeUnset := func(when string) {
		t.Helper()
		got, err := s.GetUserIdentity(ctx, "user1", "conn1")
		if err != nil {
			t.Fatalf("%s: get user identity: %v", when, err)
		}
		if got.BlockedUntil.After(time.Unix(0, 0)) {
			t.Errorf("%s: expected unset blocked until, got %v", when, got.BlockedUntil)
		}
	}

	u := storage.UserIdentity{
		UserID:      "user1",
		ConnectorID: "conn1",
		Claims: storage.Claims{
			UserID:   "user1",
			Username: "jane",
			Email:    "jane@example.com",
		},
		Consents:  make(map[string][]string),
		CreatedAt: now,
		LastLogin: now,
	}
	if err := s.CreateUserIdentity(ctx, u); err != nil {
		t.Fatalf("failed creating user identity with unset blocked until: %v", err)
	}
	mustBeUnset("created")

	// Every later login updates the identity and leaves BlockedUntil alone.
	if err := s.UpdateUserIdentity(ctx, u.UserID, u.ConnectorID, func(old storage.UserIdentity) (storage.UserIdentity, error) {
		old.LastLogin = now.Add(time.Minute)
		return old, nil
	}); err != nil {
		t.Fatalf("failed updating user identity with unset blocked until: %v", err)
	}
	mustBeUnset("updated")

	blockedUntil := now.Add(time.Hour)
	if err := s.UpdateUserIdentity(ctx, u.UserID, u.ConnectorID, func(old storage.UserIdentity) (storage.UserIdentity, error) {
		old.BlockedUntil = blockedUntil
		return old, nil
	}); err != nil {
		t.Fatalf("failed blocking user identity: %v", err)
	}
	got, err := s.GetUserIdentity(ctx, u.UserID, u.ConnectorID)
	if err != nil {
		t.Fatalf("failed getting user identity: %v", err)
	}
	if gotBlockedUntil := got.BlockedUntil.UTC().Round(time.Millisecond); !gotBlockedUntil.Equal(blockedUntil) {
		t.Errorf("blocked: expected blocked until %v, got %v", blockedUntil, gotBlockedUntil)
	}

	if err := s.UpdateUserIdentity(ctx, u.UserID, u.ConnectorID, func(old storage.UserIdentity) (storage.UserIdentity, error) {
		old.BlockedUntil = time.Time{}
		return old, nil
	}); err != nil {
		t.Fatalf("failed unblocking user identity: %v", err)
	}
	mustBeUnset("unblocked")

	if err := s.DeleteUserIdentity(ctx, u.UserID, u.ConnectorID); err != nil {
		t.Fatalf("failed deleting user identity: %v", err)
	}
}

// testAuthSessionLogoutState verifies that storage backends round-trip the
// LogoutState (including the opaque connector-specific ConnectorState used by
// SAML for InResponseTo correlation) and can clear it back to nil.
//
// Backends serialize LogoutState differently (etcd/kubernetes embed a struct,
// while SQL and ent store a JSON blob); without this
// test, missing a field in any of those mirrors would silently break SAML SLO
// at runtime with "No logout in progress." after the upstream redirect.
func testAuthSessionLogoutState(t *testing.T, s storage.Storage) {
	ctx := t.Context()

	now := time.Now().UTC().Round(time.Millisecond)

	session := storage.AuthSession{
		ID:             storage.NewID(),
		Secret:         storage.NewID(),
		UserID:         "user-logout",
		ConnectorID:    "conn-logout",
		ClientStates:   map[string]*storage.ClientAuthState{},
		CreatedAt:      now,
		LastActivity:   now,
		AbsoluteExpiry: now.Add(24 * time.Hour),
		IdleExpiry:     now.Add(1 * time.Hour),
	}

	if err := s.CreateAuthSession(ctx, session); err != nil {
		t.Fatalf("create auth session: %v", err)
	}
	t.Cleanup(func() {
		_ = s.DeleteAuthSession(ctx, session.ID)
	})

	// Initially LogoutState must be nil.
	got, err := s.GetAuthSession(ctx, session.ID)
	if err != nil {
		t.Fatalf("get auth session: %v", err)
	}
	if got.LogoutState != nil {
		t.Fatalf("expected nil LogoutState on fresh session, got %+v", got.LogoutState)
	}

	// Set LogoutState with a non-trivial ConnectorState (mimics SAML's
	// outgoing LogoutRequest ID used for InResponseTo correlation).
	want := &storage.LogoutState{
		PostLogoutRedirectURI: "https://app.example.com/done",
		State:                 "client-state-xyz",
		ClientID:              "client1",
		ConnectorID:           session.ConnectorID,
		ConnectorState:        []byte("_saml_request_id_12345"),
	}
	if err := s.UpdateAuthSession(ctx, session.ID, func(old storage.AuthSession) (storage.AuthSession, error) {
		old.LogoutState = want
		return old, nil
	}); err != nil {
		t.Fatalf("update auth session with LogoutState: %v", err)
	}

	got, err = s.GetAuthSession(ctx, session.ID)
	if err != nil {
		t.Fatalf("get auth session after LogoutState write: %v", err)
	}
	if got.LogoutState == nil {
		t.Fatalf("expected LogoutState to round-trip, got nil")
	}
	if diff := pretty.Compare(want, got.LogoutState); diff != "" {
		t.Errorf("LogoutState did not round-trip: %s", diff)
	}

	// Clear LogoutState back to nil; the storage must persist nil, not an
	// empty struct (server uses nil to mean "no logout in progress").
	if err := s.UpdateAuthSession(ctx, session.ID, func(old storage.AuthSession) (storage.AuthSession, error) {
		old.LogoutState = nil
		return old, nil
	}); err != nil {
		t.Fatalf("update auth session clearing LogoutState: %v", err)
	}

	got, err = s.GetAuthSession(ctx, session.ID)
	if err != nil {
		t.Fatalf("get auth session after LogoutState clear: %v", err)
	}
	if got.LogoutState != nil {
		t.Errorf("expected nil LogoutState after clear, got %+v", got.LogoutState)
	}
}
