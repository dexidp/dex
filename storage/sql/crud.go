package sql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dexidp/dex/storage"
)

// TODO(ericchiang): The update, insert, and select methods queries are all
// very repetitive. Consider creating them programmatically.

// keysRowID is the ID of the only row we expect to populate the "keys" table.
const keysRowID = "keys"

// encoder wraps the underlying value in a JSON marshaler which is automatically
// called by the database/sql package.
//
//	s := []string{"planes", "bears"}
//	err := db.Exec(`insert into t1 (id, things) values (1, $1)`, encoder(s))
//	if err != nil {
//		// handle error
//	}
//
//	var r []byte
//	err = db.QueryRow(`select things from t1 where id = 1;`).Scan(&r)
//	if err != nil {
//		// handle error
//	}
//	fmt.Printf("%s\n", r) // ["planes","bears"]
func encoder(i interface{}) driver.Valuer {
	return jsonEncoder{i}
}

// decoder wraps the underlying value in a JSON unmarshaler which can then be passed
// to a database Scan() method.
func decoder(i interface{}) sql.Scanner {
	return jsonDecoder{i}
}

type jsonEncoder struct {
	i interface{}
}

func (j jsonEncoder) Value() (driver.Value, error) {
	b, err := json.Marshal(j.i)
	if err != nil {
		return nil, fmt.Errorf("marshal: %v", err)
	}
	return b, nil
}

type jsonDecoder struct {
	i interface{}
}

func (j jsonDecoder) Scan(dest interface{}) error {
	if dest == nil {
		return errors.New("nil value")
	}
	b, ok := dest.([]byte)
	if !ok {
		return fmt.Errorf("expected []byte got %T", dest)
	}
	if err := json.Unmarshal(b, &j.i); err != nil {
		return fmt.Errorf("unmarshal: %v", err)
	}
	return nil
}

// Abstract conn vs trans.
type querier interface {
	QueryRow(query string, args ...interface{}) *sql.Row
}

// Abstract row vs rows.
type scanner interface {
	Scan(dest ...interface{}) error
}

var _ storage.Storage = (*conn)(nil)

func (c *conn) GarbageCollect(ctc context.Context, now time.Time) (storage.GCResult, error) {
	result := storage.GCResult{}

	r, err := c.Exec(`delete from auth_request where expiry < $1`, now)
	if err != nil {
		return result, fmt.Errorf("gc auth_request: %v", err)
	}
	if n, err := r.RowsAffected(); err == nil {
		result.AuthRequests = n
	}

	// The expiry of the GCDueCount-th earliest auth request left, if there are
	// that many.
	var due time.Time
	err = c.QueryRow(`select expiry from auth_request order by expiry limit 1 offset $1`, storage.GCDueCount-1).Scan(&due)
	switch {
	case err == nil:
		result.Due = due
	case errors.Is(err, sql.ErrNoRows):
	default:
		return result, fmt.Errorf("gc auth_request due: %v", err)
	}

	r, err = c.Exec(`delete from auth_code where expiry < $1`, now)
	if err != nil {
		return result, fmt.Errorf("gc auth_code: %v", err)
	}
	if n, err := r.RowsAffected(); err == nil {
		result.AuthCodes = n
	}

	r, err = c.Exec(`delete from device_request where expiry < $1`, now)
	if err != nil {
		return result, fmt.Errorf("gc device_request: %v", err)
	}
	if n, err := r.RowsAffected(); err == nil {
		result.DeviceRequests = n
	}

	r, err = c.Exec(`delete from device_token where expiry < $1`, now)
	if err != nil {
		return result, fmt.Errorf("gc device_token: %v", err)
	}
	if n, err := r.RowsAffected(); err == nil {
		result.DeviceTokens = n
	}

	r, err = c.Exec(`delete from auth_session where absolute_expiry < $1 OR idle_expiry < $2`, now, now)
	if err != nil {
		return result, fmt.Errorf("gc auth_session: %v", err)
	}
	if n, err := r.RowsAffected(); err == nil {
		result.AuthSessions = n
	}

	return result, nil
}

func (c *conn) CreateAuthRequest(ctx context.Context, a storage.AuthRequest) error {
	_, err := c.Exec(`
		insert into auth_request (
			id, client_id, response_types, scopes, redirect_uri, nonce, state,
			force_approval_prompt, logged_in,
			claims_user_id, claims_username, claims_preferred_username,
			claims_email, claims_email_verified, claims_groups,
			connector_id, connector_data,
			expiry,
			code_challenge, code_challenge_method,
			hmac_key,
			mfa_validated,
			webauthn_session_data,
			prompt, max_age, auth_time
		)
		values (
			$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26
		);
	`,
		a.ID, a.ClientID, encoder(a.ResponseTypes), encoder(a.Scopes), a.RedirectURI, a.Nonce, a.State,
		a.ForceApprovalPrompt, a.LoggedIn,
		a.Claims.UserID, a.Claims.Username, a.Claims.PreferredUsername,
		a.Claims.Email, a.Claims.EmailVerified, encoder(a.Claims.Groups),
		a.ConnectorID, a.ConnectorData,
		a.Expiry,
		a.PKCE.CodeChallenge, a.PKCE.CodeChallengeMethod,
		a.HMACKey,
		a.MFAValidated,
		a.WebAuthnSessionData,
		a.Prompt, a.MaxAge, a.AuthTime,
	)
	if err != nil {
		if c.alreadyExistsCheck(err) {
			return storage.ErrAlreadyExists
		}
		return fmt.Errorf("insert auth request: %v", err)
	}
	return nil
}

func (c *conn) UpdateAuthRequest(ctx context.Context, id string, updater func(a storage.AuthRequest) (storage.AuthRequest, error)) error {
	return c.execTxWithRetry(ctx, func(tx *trans) error {
		r, err := getAuthRequest(ctx, tx, id)
		if err != nil {
			return err
		}

		a, err := updater(r)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`
			update auth_request
			set
				client_id = $1, response_types = $2, scopes = $3, redirect_uri = $4,
				nonce = $5, state = $6, force_approval_prompt = $7, logged_in = $8,
				claims_user_id = $9, claims_username = $10, claims_preferred_username = $11,
				claims_email = $12, claims_email_verified = $13,
				claims_groups = $14,
				connector_id = $15, connector_data = $16,
				expiry = $17,
				code_challenge = $18, code_challenge_method = $19,
				hmac_key = $20,
				mfa_validated = $21,
				webauthn_session_data = $22,
				prompt = $23, max_age = $24, auth_time = $25
			where id = $26;
		`,
			a.ClientID, encoder(a.ResponseTypes), encoder(a.Scopes), a.RedirectURI, a.Nonce, a.State,
			a.ForceApprovalPrompt, a.LoggedIn,
			a.Claims.UserID, a.Claims.Username, a.Claims.PreferredUsername,
			a.Claims.Email, a.Claims.EmailVerified,
			encoder(a.Claims.Groups),
			a.ConnectorID, a.ConnectorData,
			a.Expiry,
			a.PKCE.CodeChallenge, a.PKCE.CodeChallengeMethod, a.HMACKey,
			a.MFAValidated,
			a.WebAuthnSessionData,
			a.Prompt, a.MaxAge, a.AuthTime,
			r.ID,
		)
		if err != nil {
			return fmt.Errorf("update auth request: %w", err)
		}
		return nil
	})
}

func (c *conn) GetAuthRequest(ctx context.Context, id string) (storage.AuthRequest, error) {
	return getAuthRequest(ctx, c, id)
}

func getAuthRequest(ctx context.Context, q querier, id string) (a storage.AuthRequest, err error) {
	err = q.QueryRow(`
		select
			id, client_id, response_types, scopes, redirect_uri, nonce, state,
			force_approval_prompt, logged_in,
			claims_user_id, claims_username, claims_preferred_username,
			claims_email, claims_email_verified, claims_groups,
			connector_id, connector_data, expiry,
			code_challenge, code_challenge_method, hmac_key,
			mfa_validated,
			webauthn_session_data,
			prompt, max_age, auth_time
		from auth_request where id = $1;
	`, id).Scan(
		&a.ID, &a.ClientID, decoder(&a.ResponseTypes), decoder(&a.Scopes), &a.RedirectURI, &a.Nonce, &a.State,
		&a.ForceApprovalPrompt, &a.LoggedIn,
		&a.Claims.UserID, &a.Claims.Username, &a.Claims.PreferredUsername,
		&a.Claims.Email, &a.Claims.EmailVerified,
		decoder(&a.Claims.Groups),
		&a.ConnectorID, &a.ConnectorData, &a.Expiry,
		&a.PKCE.CodeChallenge, &a.PKCE.CodeChallengeMethod, &a.HMACKey,
		&a.MFAValidated,
		&a.WebAuthnSessionData,
		&a.Prompt, &a.MaxAge, &a.AuthTime,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return a, storage.ErrNotFound
		}
		return a, fmt.Errorf("select auth request: %w", err)
	}
	a.AuthTime = fromStoredTime(a.AuthTime)
	return a, nil
}

func (c *conn) CreateAuthCode(ctx context.Context, a storage.AuthCode) error {
	_, err := c.Exec(`
		insert into auth_code (
			id, client_id, scopes, nonce, redirect_uri,
			claims_user_id, claims_username, claims_preferred_username,
			claims_email, claims_email_verified, claims_groups,
			connector_id, connector_data,
			expiry,
			code_challenge, code_challenge_method,
			auth_time, session_id
		)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18);
	`,
		a.ID, a.ClientID, encoder(a.Scopes), a.Nonce, a.RedirectURI, a.Claims.UserID,
		a.Claims.Username, a.Claims.PreferredUsername, a.Claims.Email, a.Claims.EmailVerified,
		encoder(a.Claims.Groups), a.ConnectorID, a.ConnectorData, a.Expiry,
		a.PKCE.CodeChallenge, a.PKCE.CodeChallengeMethod,
		a.AuthTime, a.SessionID,
	)
	if err != nil {
		if c.alreadyExistsCheck(err) {
			return storage.ErrAlreadyExists
		}
		return fmt.Errorf("insert auth code: %v", err)
	}
	return nil
}

func (c *conn) GetAuthCode(ctx context.Context, id string) (a storage.AuthCode, err error) {
	err = c.QueryRow(`
		select
			id, client_id, scopes, nonce, redirect_uri,
			claims_user_id, claims_username, claims_preferred_username,
			claims_email, claims_email_verified, claims_groups,
			connector_id, connector_data,
			expiry,
			code_challenge, code_challenge_method,
			auth_time, session_id
		from auth_code where id = $1;
	`, id).Scan(
		&a.ID, &a.ClientID, decoder(&a.Scopes), &a.Nonce, &a.RedirectURI, &a.Claims.UserID,
		&a.Claims.Username, &a.Claims.PreferredUsername, &a.Claims.Email, &a.Claims.EmailVerified,
		decoder(&a.Claims.Groups), &a.ConnectorID, &a.ConnectorData, &a.Expiry,
		&a.PKCE.CodeChallenge, &a.PKCE.CodeChallengeMethod,
		&a.AuthTime, &a.SessionID,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return a, storage.ErrNotFound
		}
		return a, fmt.Errorf("select auth code: %v", err)
	}
	a.AuthTime = fromStoredTime(a.AuthTime)
	return a, nil
}

func (c *conn) CreateRefresh(ctx context.Context, r storage.RefreshToken) error {
	_, err := c.Exec(`
		insert into refresh_token (
			id, client_id, scopes, nonce,
			claims_user_id, claims_username, claims_preferred_username,
			claims_email, claims_email_verified, claims_groups,
			connector_id, connector_data,
			token, obsolete_token, created_at, last_used, rotation
		)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17);
	`,
		r.ID, r.ClientID, encoder(r.Scopes), r.Nonce,
		r.Claims.UserID, r.Claims.Username, r.Claims.PreferredUsername,
		r.Claims.Email, r.Claims.EmailVerified,
		encoder(r.Claims.Groups),
		r.ConnectorID, r.ConnectorData,
		r.Token, r.ObsoleteToken, r.CreatedAt, r.LastUsed, encoder(r.Rotation),
	)
	if err != nil {
		if c.alreadyExistsCheck(err) {
			return storage.ErrAlreadyExists
		}
		return fmt.Errorf("insert refresh_token: %v", err)
	}
	return nil
}

func (c *conn) UpdateRefreshToken(ctx context.Context, id string, updater func(old storage.RefreshToken) (storage.RefreshToken, error)) error {
	return c.ExecTx(func(tx *trans) error {
		query := selectRefresh
		// MySQL's default isolation permits two readers to see the same
		// unreserved row. Serialize the read with the following update.
		if c.flavor == &flavorMySQL {
			query += " FOR UPDATE"
		}
		r, err := scanRefresh(tx.QueryRow(query, id))
		if err != nil {
			return err
		}
		if r, err = updater(r); err != nil {
			return err
		}
		_, err = tx.Exec(`
			update refresh_token
			set
				client_id = $1,
				scopes = $2,
				nonce = $3,
				claims_user_id = $4,
				claims_username = $5,
				claims_preferred_username = $6,
				claims_email = $7,
				claims_email_verified = $8,
				claims_groups = $9,
				connector_id = $10,
				connector_data = $11,
				token = $12,
				obsolete_token = $13,
				created_at = $14,
				last_used = $15,
				rotation = $16
			where
				id = $17
		`,
			r.ClientID, encoder(r.Scopes), r.Nonce,
			r.Claims.UserID, r.Claims.Username, r.Claims.PreferredUsername,
			r.Claims.Email, r.Claims.EmailVerified,
			encoder(r.Claims.Groups),
			r.ConnectorID, r.ConnectorData,
			r.Token, r.ObsoleteToken, r.CreatedAt, r.LastUsed, encoder(r.Rotation), id,
		)
		if err != nil {
			return fmt.Errorf("update refresh token: %v", err)
		}
		return nil
	})
}

func (c *conn) GetRefresh(ctx context.Context, id string) (storage.RefreshToken, error) {
	return scanRefresh(c.QueryRow(selectRefresh, id))
}

const selectRefresh = `
		select
			id, client_id, scopes, nonce,
			claims_user_id, claims_username, claims_preferred_username,
			claims_email, claims_email_verified,
			claims_groups,
			connector_id, connector_data,
			token, obsolete_token, created_at, last_used, rotation
		from refresh_token where id = $1`

func (c *conn) ListRefreshTokens(ctx context.Context) ([]storage.RefreshToken, error) {
	rows, err := c.Query(`
		select
			id, client_id, scopes, nonce,
			claims_user_id, claims_username, claims_preferred_username,
			claims_email, claims_email_verified, claims_groups,
			connector_id, connector_data,
			token, obsolete_token, created_at, last_used, rotation
		from refresh_token;
	`)
	if err != nil {
		return nil, fmt.Errorf("query: %v", err)
	}
	defer rows.Close()

	var tokens []storage.RefreshToken
	for rows.Next() {
		r, err := scanRefresh(rows)
		if err != nil {
			return nil, err
		}
		tokens = append(tokens, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("scan: %v", err)
	}
	return tokens, nil
}

func scanRefresh(s scanner) (r storage.RefreshToken, err error) {
	var rotation []byte
	err = s.Scan(
		&r.ID, &r.ClientID, decoder(&r.Scopes), &r.Nonce,
		&r.Claims.UserID, &r.Claims.Username, &r.Claims.PreferredUsername,
		&r.Claims.Email, &r.Claims.EmailVerified,
		decoder(&r.Claims.Groups),
		&r.ConnectorID, &r.ConnectorData,
		&r.Token, &r.ObsoleteToken, &r.CreatedAt, &r.LastUsed, &rotation,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return r, storage.ErrNotFound
		}
		return r, fmt.Errorf("scan refresh_token: %v", err)
	}
	if rotation != nil {
		if err := json.Unmarshal(rotation, &r.Rotation); err != nil {
			return r, fmt.Errorf("decode refresh rotation: %w", err)
		}
	}
	return r, nil
}

func (c *conn) UpdateKeys(ctx context.Context, updater func(old storage.Keys) (storage.Keys, error)) error {
	return c.ExecTx(func(tx *trans) error {
		firstUpdate := false
		// TODO(ericchiang): errors may cause a transaction be rolled back by the SQL
		// server. Test this, and consider adding a COUNT() command beforehand.
		old, err := getKeys(ctx, tx)
		if err != nil {
			if err != storage.ErrNotFound {
				return fmt.Errorf("get keys: %v", err)
			}
			firstUpdate = true
			old = storage.Keys{}
		}

		nk, err := updater(old)
		if err != nil {
			return err
		}

		if firstUpdate {
			_, err = tx.Exec(`
				insert into keys (
					id, verification_keys, signing_key, signing_key_pub, next_rotation, id_tokens_valid_for
				)
				values ($1, $2, $3, $4, $5, $6);
			`,
				keysRowID, encoder(nk.VerificationKeys), encoder(nk.SigningKey),
				encoder(nk.SigningKeyPub), nk.NextRotation, nk.IDTokensValidFor,
			)
			if err != nil {
				return fmt.Errorf("insert: %v", err)
			}
		} else {
			_, err = tx.Exec(`
				update keys
				set
				    verification_keys = $1,
					signing_key = $2,
					signing_key_pub = $3,
					next_rotation = $4,
					id_tokens_valid_for = $5
				where id = $6;
			`,
				encoder(nk.VerificationKeys), encoder(nk.SigningKey),
				encoder(nk.SigningKeyPub), nk.NextRotation, nk.IDTokensValidFor, keysRowID,
			)
			if err != nil {
				return fmt.Errorf("update: %v", err)
			}
		}
		return nil
	})
}

func (c *conn) GetKeys(ctx context.Context) (keys storage.Keys, err error) {
	return getKeys(ctx, c)
}

func getKeys(ctx context.Context, q querier) (keys storage.Keys, err error) {
	err = q.QueryRow(`
		select
			verification_keys, signing_key, signing_key_pub, next_rotation, id_tokens_valid_for
		from keys
		where id=$1
	`, keysRowID).Scan(
		decoder(&keys.VerificationKeys), decoder(&keys.SigningKey),
		decoder(&keys.SigningKeyPub), &keys.NextRotation, &keys.IDTokensValidFor,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return keys, storage.ErrNotFound
		}
		return keys, fmt.Errorf("query keys: %v", err)
	}
	return keys, nil
}

func (c *conn) UpdateClient(ctx context.Context, id string, updater func(old storage.Client) (storage.Client, error)) error {
	return c.execTxWithRetry(ctx, func(tx *trans) error {
		cli, err := getClient(ctx, tx, id)
		if err != nil {
			return err
		}
		nc, err := updater(cli)
		if err != nil {
			return err
		}

		_, err = tx.Exec(`
			update client
			set
				secret = $1,
				redirect_uris = $2,
				trusted_peers = $3,
				public = $4,
				name = $5,
				logo_url = $6,
				allowed_connectors = $7,
				mfa_chain = $8,
				post_logout_redirect_uris = $9,
				sso_shared_with = $10,
				backchannel_logout_uri = $11,
				refresh_token_lifetime = $12,
				client_credentials_claims = $13,
				grant_types = $14,
				initiate_login_uri = $15,
				default_scopes = $16,
				expiry = $17
			where id = $18;
		`, nc.Secret, encoder(nc.RedirectURIs), encoder(nc.TrustedPeers), nc.Public, nc.Name, nc.LogoURL, encoder(nc.AllowedConnectors), encoder(nc.MFAChain), encoder(nc.PostLogoutRedirectURIs), encoder(nc.SSOSharedWith), nc.BackchannelLogoutURI, nc.RefreshTokenLifetime, encoder(nc.ClientCredentialsClaims), encoder(nc.GrantTypes), nc.InitiateLoginURI, encoder(nc.DefaultScopes), encoder(nc.Expiry), id,
		)
		if err != nil {
			return fmt.Errorf("update client: %w", err)
		}
		return nil
	})
}

func (c *conn) CreateClient(ctx context.Context, cli storage.Client) error {
	_, err := c.Exec(`
		insert into client (
			id, secret, redirect_uris, trusted_peers, public, name, logo_url, allowed_connectors, mfa_chain, post_logout_redirect_uris, sso_shared_with, backchannel_logout_uri, refresh_token_lifetime, client_credentials_claims, grant_types, initiate_login_uri, default_scopes, expiry
		)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18);
	`,
		cli.ID, cli.Secret, encoder(cli.RedirectURIs), encoder(cli.TrustedPeers),
		cli.Public, cli.Name, cli.LogoURL, encoder(cli.AllowedConnectors), encoder(cli.MFAChain), encoder(cli.PostLogoutRedirectURIs), encoder(cli.SSOSharedWith), cli.BackchannelLogoutURI, cli.RefreshTokenLifetime, encoder(cli.ClientCredentialsClaims), encoder(cli.GrantTypes), cli.InitiateLoginURI, encoder(cli.DefaultScopes), encoder(cli.Expiry),
	)
	if err != nil {
		if c.alreadyExistsCheck(err) {
			return storage.ErrAlreadyExists
		}
		return fmt.Errorf("insert client: %v", err)
	}
	return nil
}

func getClient(ctx context.Context, q querier, id string) (storage.Client, error) {
	return scanClient(q.QueryRow(`
		select
			id, secret, redirect_uris, trusted_peers, public, name, logo_url, allowed_connectors, mfa_chain, post_logout_redirect_uris, sso_shared_with, backchannel_logout_uri, refresh_token_lifetime, client_credentials_claims, grant_types, initiate_login_uri, default_scopes, expiry
	    from client where id = $1;
	`, id))
}

func (c *conn) GetClient(ctx context.Context, id string) (storage.Client, error) {
	return getClient(ctx, c, id)
}

func (c *conn) ListClients(ctx context.Context) ([]storage.Client, error) {
	rows, err := c.Query(`
		select
			id, secret, redirect_uris, trusted_peers, public, name, logo_url, allowed_connectors, mfa_chain, post_logout_redirect_uris, sso_shared_with, backchannel_logout_uri, refresh_token_lifetime, client_credentials_claims, grant_types, initiate_login_uri, default_scopes, expiry
		from client;
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var clients []storage.Client
	for rows.Next() {
		cli, err := scanClient(rows)
		if err != nil {
			return nil, err
		}
		clients = append(clients, cli)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return clients, nil
}

func scanClient(s scanner) (cli storage.Client, err error) {
	var allowedConnectors []byte
	var mfaChain []byte
	var postLogoutRedirectURIs []byte
	var ssoSharedWith []byte
	var clientCredentialsClaims []byte
	var grantTypes []byte
	var defaultScopes []byte
	var expiry []byte
	err = s.Scan(
		&cli.ID, &cli.Secret, decoder(&cli.RedirectURIs), decoder(&cli.TrustedPeers),
		&cli.Public, &cli.Name, &cli.LogoURL, &allowedConnectors, &mfaChain, &postLogoutRedirectURIs, &ssoSharedWith, &cli.BackchannelLogoutURI, &cli.RefreshTokenLifetime, &clientCredentialsClaims, &grantTypes, &cli.InitiateLoginURI, &defaultScopes, &expiry,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return cli, storage.ErrNotFound
		}
		return cli, fmt.Errorf("get client: %w", err)
	}
	if len(allowedConnectors) > 0 {
		if err := json.Unmarshal(allowedConnectors, &cli.AllowedConnectors); err != nil {
			return cli, fmt.Errorf("unmarshal client allowed connectors: %v", err)
		}
	}
	if len(grantTypes) > 0 {
		if err := json.Unmarshal(grantTypes, &cli.GrantTypes); err != nil {
			return cli, fmt.Errorf("unmarshal client grant types: %v", err)
		}
	}
	if len(defaultScopes) > 0 {
		if err := json.Unmarshal(defaultScopes, &cli.DefaultScopes); err != nil {
			return cli, fmt.Errorf("unmarshal client default scopes: %v", err)
		}
	}
	if len(mfaChain) > 0 {
		if err := json.Unmarshal(mfaChain, &cli.MFAChain); err != nil {
			return cli, fmt.Errorf("unmarshal client mfa chain: %v", err)
		}
	}
	if len(postLogoutRedirectURIs) > 0 {
		if err := json.Unmarshal(postLogoutRedirectURIs, &cli.PostLogoutRedirectURIs); err != nil {
			return cli, fmt.Errorf("unmarshal client post logout redirect uris: %v", err)
		}
	}
	if len(ssoSharedWith) > 0 {
		if err := json.Unmarshal(ssoSharedWith, &cli.SSOSharedWith); err != nil {
			return cli, fmt.Errorf("unmarshal client sso shared with: %v", err)
		}
	}
	if len(clientCredentialsClaims) > 0 {
		if err := json.Unmarshal(clientCredentialsClaims, &cli.ClientCredentialsClaims); err != nil {
			return cli, fmt.Errorf("unmarshal client credentials claims: %v", err)
		}
	}
	if len(expiry) > 0 && string(expiry) != "null" {
		if err := json.Unmarshal(expiry, &cli.Expiry); err != nil {
			return cli, fmt.Errorf("unmarshal client expiry: %v", err)
		}
	}
	return cli, nil
}

func (c *conn) CreatePassword(ctx context.Context, p storage.Password) error {
	p.Email = strings.ToLower(p.Email)
	_, err := c.Exec(`
		insert into password (
			email, hash, username, preferred_username, user_id, groups, name, email_verified
		)
		values (
			$1, $2, $3, $4, $5, $6, $7, $8
		);
	`,
		p.Email, p.Hash, p.Username, p.PreferredUsername, p.UserID, encoder(p.Groups), p.Name, p.EmailVerified,
	)
	if err != nil {
		if c.alreadyExistsCheck(err) {
			return storage.ErrAlreadyExists
		}
		return fmt.Errorf("insert password: %v", err)
	}
	return nil
}

func (c *conn) UpdatePassword(ctx context.Context, email string, updater func(p storage.Password) (storage.Password, error)) error {
	return c.execTxWithRetry(ctx, func(tx *trans) error {
		p, err := getPassword(ctx, tx, email)
		if err != nil {
			return err
		}

		np, err := updater(p)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`
			update password
			set
				hash = $1, username = $2, preferred_username = $3, user_id = $4, groups = $5, name = $6, email_verified = $7
			where email = $8;
		`,
			np.Hash, np.Username, np.PreferredUsername, np.UserID, encoder(np.Groups), np.Name, np.EmailVerified, p.Email,
		)
		if err != nil {
			return fmt.Errorf("update password: %w", err)
		}
		return nil
	})
}

func (c *conn) GetPassword(ctx context.Context, email string) (storage.Password, error) {
	return getPassword(ctx, c, email)
}

func getPassword(ctx context.Context, q querier, email string) (p storage.Password, err error) {
	return scanPassword(q.QueryRow(`
		select
			email, hash, username, preferred_username, user_id, groups, name, email_verified
		from password where email = $1;
	`, strings.ToLower(email)))
}

func (c *conn) ListPasswords(ctx context.Context) ([]storage.Password, error) {
	rows, err := c.Query(`
		select
			email, hash, username, preferred_username, user_id, groups, name, email_verified
		from password;
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var passwords []storage.Password
	for rows.Next() {
		p, err := scanPassword(rows)
		if err != nil {
			return nil, err
		}
		passwords = append(passwords, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return passwords, nil
}

func scanPassword(s scanner) (p storage.Password, err error) {
	var emailVerified sql.NullBool
	err = s.Scan(
		&p.Email, &p.Hash, &p.Username, &p.PreferredUsername, &p.UserID, decoder(&p.Groups), &p.Name, &emailVerified,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return p, storage.ErrNotFound
		}
		return p, fmt.Errorf("select password: %w", err)
	}
	if emailVerified.Valid {
		p.EmailVerified = &emailVerified.Bool
	}
	return p, nil
}

func (c *conn) CreateOfflineSessions(ctx context.Context, s storage.OfflineSessions) error {
	_, err := c.Exec(`
		insert into offline_session (
			user_id, conn_id, refresh, connector_data
		)
		values (
			$1, $2, $3, $4
		);
	`,
		s.UserID, s.ConnID, encoder(s.Refresh), s.ConnectorData,
	)
	if err != nil {
		if c.alreadyExistsCheck(err) {
			return storage.ErrAlreadyExists
		}
		return fmt.Errorf("insert offline session: %v", err)
	}
	return nil
}

func (c *conn) UpdateOfflineSessions(ctx context.Context, userID string, connID string, updater func(s storage.OfflineSessions) (storage.OfflineSessions, error)) error {
	return c.ExecTx(func(tx *trans) error {
		s, err := getOfflineSessions(ctx, tx, userID, connID)
		if err != nil {
			return err
		}

		newSession, err := updater(s)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`
			update offline_session
			set
				refresh = $1,
				connector_data = $2
			where user_id = $3 AND conn_id = $4;
		`,
			encoder(newSession.Refresh), newSession.ConnectorData, s.UserID, s.ConnID,
		)
		if err != nil {
			return fmt.Errorf("update offline session: %v", err)
		}
		return nil
	})
}

func (c *conn) GetOfflineSessions(ctx context.Context, userID string, connID string) (storage.OfflineSessions, error) {
	return getOfflineSessions(ctx, c, userID, connID)
}

func getOfflineSessions(ctx context.Context, q querier, userID string, connID string) (storage.OfflineSessions, error) {
	return scanOfflineSessions(q.QueryRow(`
		select
			user_id, conn_id, refresh, connector_data
		from offline_session
		where user_id = $1 AND conn_id = $2;
		`, userID, connID))
}

func scanOfflineSessions(s scanner) (o storage.OfflineSessions, err error) {
	err = s.Scan(
		&o.UserID, &o.ConnID, decoder(&o.Refresh), &o.ConnectorData,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return o, storage.ErrNotFound
		}
		return o, fmt.Errorf("select offline session: %v", err)
	}
	return o, nil
}

func (c *conn) CreateUserIdentity(ctx context.Context, u storage.UserIdentity) error {
	_, err := c.Exec(`
		insert into user_identity (
			user_id, connector_id,
			claims_user_id, claims_username, claims_preferred_username,
			claims_email, claims_email_verified, claims_groups,
			consents, mfa_secrets, webauthn_credentials,
			created_at, last_login, blocked_until
		)
		values (
			$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14
		);
	`,
		u.UserID, u.ConnectorID,
		u.Claims.UserID, u.Claims.Username, u.Claims.PreferredUsername,
		u.Claims.Email, u.Claims.EmailVerified, encoder(u.Claims.Groups),
		encoder(u.Consents), encoder(u.MFASecrets), encoder(u.WebAuthnCredentials),
		u.CreatedAt, u.LastLogin, u.BlockedUntil,
	)
	if err != nil {
		if c.alreadyExistsCheck(err) {
			return storage.ErrAlreadyExists
		}
		return fmt.Errorf("insert user identity: %v", err)
	}
	return nil
}

func (c *conn) UpdateUserIdentity(ctx context.Context, userID, connectorID string, updater func(u storage.UserIdentity) (storage.UserIdentity, error)) error {
	return c.execTxWithRetry(ctx, func(tx *trans) error {
		u, err := getUserIdentity(ctx, tx, userID, connectorID)
		if err != nil {
			return err
		}

		newIdentity, err := updater(u)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`
			update user_identity
			set
				claims_user_id = $1,
				claims_username = $2,
				claims_preferred_username = $3,
				claims_email = $4,
				claims_email_verified = $5,
				claims_groups = $6,
				consents = $7,
				mfa_secrets = $8,
				webauthn_credentials = $9,
				created_at = $10,
				last_login = $11,
				blocked_until = $12
			where user_id = $13 AND connector_id = $14;
		`,
			newIdentity.Claims.UserID, newIdentity.Claims.Username, newIdentity.Claims.PreferredUsername,
			newIdentity.Claims.Email, newIdentity.Claims.EmailVerified, encoder(newIdentity.Claims.Groups),
			encoder(newIdentity.Consents), encoder(newIdentity.MFASecrets), encoder(newIdentity.WebAuthnCredentials),
			newIdentity.CreatedAt, newIdentity.LastLogin, newIdentity.BlockedUntil,
			u.UserID, u.ConnectorID,
		)
		if err != nil {
			return fmt.Errorf("update user identity: %w", err)
		}
		return nil
	})
}

func (c *conn) GetUserIdentity(ctx context.Context, userID, connectorID string) (storage.UserIdentity, error) {
	return getUserIdentity(ctx, c, userID, connectorID)
}

func getUserIdentity(ctx context.Context, q querier, userID, connectorID string) (storage.UserIdentity, error) {
	return scanUserIdentity(q.QueryRow(`
		select
			user_id, connector_id,
			claims_user_id, claims_username, claims_preferred_username,
			claims_email, claims_email_verified, claims_groups,
			consents, mfa_secrets, webauthn_credentials,
			created_at, last_login, blocked_until
		from user_identity
		where user_id = $1 AND connector_id = $2;
		`, userID, connectorID))
}

func (c *conn) ListUserIdentities(ctx context.Context) ([]storage.UserIdentity, error) {
	rows, err := c.Query(`
		select
			user_id, connector_id,
			claims_user_id, claims_username, claims_preferred_username,
			claims_email, claims_email_verified, claims_groups,
			consents, mfa_secrets, webauthn_credentials,
			created_at, last_login, blocked_until
		from user_identity;
	`)
	if err != nil {
		return nil, fmt.Errorf("query: %v", err)
	}
	defer rows.Close()

	var identities []storage.UserIdentity
	for rows.Next() {
		u, err := scanUserIdentity(rows)
		if err != nil {
			return nil, err
		}
		identities = append(identities, u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("scan: %v", err)
	}
	return identities, nil
}

func scanUserIdentity(s scanner) (u storage.UserIdentity, err error) {
	var mfaSecrets, webauthnCreds []byte
	err = s.Scan(
		&u.UserID, &u.ConnectorID,
		&u.Claims.UserID, &u.Claims.Username, &u.Claims.PreferredUsername,
		&u.Claims.Email, &u.Claims.EmailVerified, decoder(&u.Claims.Groups),
		decoder(&u.Consents), &mfaSecrets, &webauthnCreds,
		&u.CreatedAt, &u.LastLogin, &u.BlockedUntil,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return u, storage.ErrNotFound
		}
		return u, fmt.Errorf("select user identity: %w", err)
	}
	if u.Consents == nil {
		u.Consents = make(map[string][]string)
	}
	if len(mfaSecrets) > 0 {
		if err := json.Unmarshal(mfaSecrets, &u.MFASecrets); err != nil {
			return u, fmt.Errorf("unmarshal user identity mfa secrets: %v", err)
		}
	}
	if len(webauthnCreds) > 0 {
		if err := json.Unmarshal(webauthnCreds, &u.WebAuthnCredentials); err != nil {
			return u, fmt.Errorf("unmarshal user identity webauthn credentials: %v", err)
		}
	}
	return u, nil
}

func (c *conn) DeleteUserIdentity(ctx context.Context, userID, connectorID string) error {
	result, err := c.Exec(`delete from user_identity where user_id = $1 AND connector_id = $2`, userID, connectorID)
	if err != nil {
		return fmt.Errorf("delete user_identity: user_id = %s, connector_id = %s: %w", userID, connectorID, err)
	}

	// For now mandate that the driver implements RowsAffected. If we ever need to support
	// a driver that doesn't implement this, we can run this in a transaction with a get beforehand.
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected: %v", err)
	}
	if n < 1 {
		return storage.ErrNotFound
	}
	return nil
}

func (c *conn) CreateAuthSession(ctx context.Context, s storage.AuthSession) error {
	_, err := c.Exec(`
		insert into auth_session (
			id, secret, user_id, connector_id,
			client_states, connector_data,
			created_at, last_activity,
			ip_address, user_agent,
			absolute_expiry, idle_expiry,
			logout_state
		)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13);
	`,
		s.ID, s.Secret, s.UserID, s.ConnectorID,
		encoder(s.ClientStates), s.ConnectorData,
		s.CreatedAt, s.LastActivity,
		s.IPAddress, s.UserAgent,
		s.AbsoluteExpiry, s.IdleExpiry,
		encoder(s.LogoutState),
	)
	if err != nil {
		if c.alreadyExistsCheck(err) {
			return storage.ErrAlreadyExists
		}
		return fmt.Errorf("insert auth session: %v", err)
	}
	return nil
}

func (c *conn) UpdateAuthSession(ctx context.Context, id string, updater func(s storage.AuthSession) (storage.AuthSession, error)) error {
	return c.execTxWithRetry(ctx, func(tx *trans) error {
		s, err := getAuthSession(ctx, tx, id)
		if err != nil {
			return err
		}

		newSession, err := updater(s)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`
			update auth_session
			set
				client_states = $1,
				connector_data = $2,
				last_activity = $3,
				ip_address = $4,
				user_agent = $5,
				idle_expiry = $6,
				logout_state = $7
			where id = $8;
		`,
			encoder(newSession.ClientStates),
			newSession.ConnectorData,
			newSession.LastActivity,
			newSession.IPAddress, newSession.UserAgent,
			newSession.IdleExpiry,
			encoder(newSession.LogoutState),
			id,
		)
		if err != nil {
			return fmt.Errorf("update auth session: %w", err)
		}
		return nil
	})
}

func (c *conn) GetAuthSession(ctx context.Context, id string) (storage.AuthSession, error) {
	return getAuthSession(ctx, c, id)
}

const authSessionColumns = `
	id, secret, user_id, connector_id,
	client_states, connector_data,
	created_at, last_activity,
	ip_address, user_agent,
	absolute_expiry, idle_expiry,
	logout_state
`

func getAuthSession(ctx context.Context, q querier, id string) (storage.AuthSession, error) {
	return scanAuthSession(q.QueryRow(`
		select `+authSessionColumns+`
		from auth_session
		where id = $1;
	`, id))
}

func scanAuthSession(s scanner) (session storage.AuthSession, err error) {
	var logoutState []byte
	err = s.Scan(
		&session.ID, &session.Secret, &session.UserID, &session.ConnectorID,
		decoder(&session.ClientStates), &session.ConnectorData,
		&session.CreatedAt, &session.LastActivity,
		&session.IPAddress, &session.UserAgent,
		&session.AbsoluteExpiry, &session.IdleExpiry,
		&logoutState,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return session, storage.ErrNotFound
		}
		return session, fmt.Errorf("select auth session: %w", err)
	}
	if session.ClientStates == nil {
		session.ClientStates = make(map[string]*storage.ClientAuthState)
	}
	if len(logoutState) > 0 && string(logoutState) != "null" {
		session.LogoutState = new(storage.LogoutState)
		if err := json.Unmarshal(logoutState, session.LogoutState); err != nil {
			return session, fmt.Errorf("unmarshal auth session logout state: %v", err)
		}
	}
	return session, nil
}

func (c *conn) ListAuthSessions(ctx context.Context) ([]storage.AuthSession, error) {
	rows, err := c.Query(`select ` + authSessionColumns + ` from auth_session;`)
	if err != nil {
		return nil, fmt.Errorf("query: %v", err)
	}
	defer rows.Close()

	var sessions []storage.AuthSession
	for rows.Next() {
		s, err := scanAuthSession(rows)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("scan: %v", err)
	}
	return sessions, nil
}

func (c *conn) DeleteAuthSession(ctx context.Context, id string) error {
	result, err := c.Exec(`delete from auth_session where id = $1`, id)
	if err != nil {
		return fmt.Errorf("delete auth_session: id = %s: %w", id, err)
	}

	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected: %v", err)
	}
	if n < 1 {
		return storage.ErrNotFound
	}
	return nil
}

func (c *conn) CreateConnector(ctx context.Context, connector storage.Connector) error {
	grantTypes, err := json.Marshal(connector.GrantTypes)
	if err != nil {
		return fmt.Errorf("marshal connector grant types: %v", err)
	}
	var expiry []byte
	if connector.Expiry != nil {
		expiry, err = json.Marshal(connector.Expiry)
		if err != nil {
			return fmt.Errorf("marshal connector expiry: %v", err)
		}
	}
	_, err = c.Exec(`
		insert into connector (
			id, type, name, resource_version, config, grant_types, expiry
		)
		values (
			$1, $2, $3, $4, $5, $6, $7
		);
	`,
		connector.ID, connector.Type, connector.Name, connector.ResourceVersion, connector.Config, grantTypes, expiry,
	)
	if err != nil {
		if c.alreadyExistsCheck(err) {
			return storage.ErrAlreadyExists
		}
		return fmt.Errorf("insert connector: %v", err)
	}
	return nil
}

func (c *conn) UpdateConnector(ctx context.Context, id string, updater func(s storage.Connector) (storage.Connector, error)) error {
	return c.execTxWithRetry(ctx, func(tx *trans) error {
		connector, err := getConnector(ctx, tx, id)
		if err != nil {
			return err
		}

		newConn, err := updater(connector)
		if err != nil {
			return err
		}
		grantTypes, err := json.Marshal(newConn.GrantTypes)
		if err != nil {
			return fmt.Errorf("marshal connector grant types: %v", err)
		}
		var expiry []byte
		if newConn.Expiry != nil {
			expiry, err = json.Marshal(newConn.Expiry)
			if err != nil {
				return fmt.Errorf("marshal connector expiry: %v", err)
			}
		}
		_, err = tx.Exec(`
			update connector
			set
			    type = $1,
			    name = $2,
			    resource_version = $3,
			    config = $4,
			    grant_types = $5,
			    expiry = $6
			where id = $7;
		`,
			newConn.Type, newConn.Name, newConn.ResourceVersion, newConn.Config, grantTypes, expiry, connector.ID,
		)
		if err != nil {
			return fmt.Errorf("update connector: %w", err)
		}
		return nil
	})
}

func (c *conn) GetConnector(ctx context.Context, id string) (storage.Connector, error) {
	return getConnector(ctx, c, id)
}

func getConnector(ctx context.Context, q querier, id string) (storage.Connector, error) {
	return scanConnector(q.QueryRow(`
		select
			id, type, name, resource_version, config, grant_types, expiry
		from connector
		where id = $1;
		`, id))
}

func scanConnector(s scanner) (c storage.Connector, err error) {
	var grantTypes, expiry []byte
	err = s.Scan(
		&c.ID, &c.Type, &c.Name, &c.ResourceVersion, &c.Config, &grantTypes, &expiry,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return c, storage.ErrNotFound
		}
		return c, fmt.Errorf("select connector: %w", err)
	}
	if len(grantTypes) > 0 {
		if err := json.Unmarshal(grantTypes, &c.GrantTypes); err != nil {
			return c, fmt.Errorf("unmarshal connector grant types: %v", err)
		}
	}
	if len(expiry) > 0 {
		if err := json.Unmarshal(expiry, &c.Expiry); err != nil {
			return c, fmt.Errorf("unmarshal connector expiry: %v", err)
		}
	}
	return c, nil
}

func (c *conn) ListConnectors(ctx context.Context) ([]storage.Connector, error) {
	rows, err := c.Query(`
		select
			id, type, name, resource_version, config, grant_types, expiry
		from connector;
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var connectors []storage.Connector
	for rows.Next() {
		conn, err := scanConnector(rows)
		if err != nil {
			return nil, err
		}
		connectors = append(connectors, conn)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return connectors, nil
}

func (c *conn) DeleteAuthRequest(ctx context.Context, id string) error {
	return c.delete("auth_request", "id", id)
}

func (c *conn) DeleteAuthCode(ctx context.Context, id string) error {
	return c.delete("auth_code", "id", id)
}

func (c *conn) DeleteDeviceToken(ctx context.Context, deviceCode string) error {
	return c.delete("device_token", "device_code", deviceCode)
}

func (c *conn) DeleteClient(ctx context.Context, id string) error {
	return c.delete("client", "id", id)
}

func (c *conn) DeleteRefresh(ctx context.Context, id string) error {
	return c.delete("refresh_token", "id", id)
}

func (c *conn) DeletePassword(ctx context.Context, email string) error {
	return c.delete("password", "email", strings.ToLower(email))
}

func (c *conn) DeleteConnector(ctx context.Context, id string) error {
	return c.delete("connector", "id", id)
}

func (c *conn) DeleteOfflineSessions(ctx context.Context, userID string, connID string) error {
	result, err := c.Exec(`delete from offline_session where user_id = $1 AND conn_id = $2`, userID, connID)
	if err != nil {
		return fmt.Errorf("delete offline_session: user_id = %s, conn_id = %s", userID, connID)
	}

	// For now mandate that the driver implements RowsAffected. If we ever need to support
	// a driver that doesn't implement this, we can run this in a transaction with a get beforehand.
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected: %v", err)
	}
	if n < 1 {
		return storage.ErrNotFound
	}
	return nil
}

// Do NOT call directly. Does not escape table.
func (c *conn) delete(table, field, id string) error {
	result, err := c.Exec(`delete from `+table+` where `+field+` = $1`, id)
	if err != nil {
		return fmt.Errorf("delete %s: %v", table, id)
	}

	// For now mandate that the driver implements RowsAffected. If we ever need to support
	// a driver that doesn't implement this, we can run this in a transaction with a get beforehand.
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected: %v", err)
	}
	if n < 1 {
		return storage.ErrNotFound
	}
	return nil
}

func (c *conn) CreateDeviceRequest(ctx context.Context, d storage.DeviceRequest) error {
	_, err := c.Exec(`
		insert into device_request (
			user_code, device_code, client_id, client_secret, scopes, expiry
		)
		values (
			$1, $2, $3, $4, $5, $6
		);`,
		d.UserCode, d.DeviceCode, d.ClientID, d.ClientSecret, encoder(d.Scopes), d.Expiry,
	)
	if err != nil {
		if c.alreadyExistsCheck(err) {
			return storage.ErrAlreadyExists
		}
		return fmt.Errorf("insert device request: %v", err)
	}
	return nil
}

func (c *conn) CreateDeviceToken(ctx context.Context, t storage.DeviceToken) error {
	_, err := c.Exec(`
		insert into device_token (
			device_code, status, token, expiry, last_request, poll_interval, code_challenge, code_challenge_method
		)
		values (
			$1, $2, $3, $4, $5, $6, $7, $8
		);`,
		t.DeviceCode, t.Status, t.Token, t.Expiry, t.LastRequestTime, t.PollIntervalSeconds, t.PKCE.CodeChallenge, t.PKCE.CodeChallengeMethod,
	)
	if err != nil {
		if c.alreadyExistsCheck(err) {
			return storage.ErrAlreadyExists
		}
		return fmt.Errorf("insert device token: %v", err)
	}
	return nil
}

func (c *conn) GetDeviceRequest(ctx context.Context, userCode string) (storage.DeviceRequest, error) {
	return getDeviceRequest(ctx, c, userCode)
}

func getDeviceRequest(ctx context.Context, q querier, userCode string) (d storage.DeviceRequest, err error) {
	err = q.QueryRow(`
		select
            device_code, client_id, client_secret, scopes, expiry
		from device_request where user_code = $1;
	`, userCode).Scan(
		&d.DeviceCode, &d.ClientID, &d.ClientSecret, decoder(&d.Scopes), &d.Expiry,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return d, storage.ErrNotFound
		}
		return d, fmt.Errorf("select device token: %v", err)
	}
	d.UserCode = userCode
	return d, nil
}

func (c *conn) GetDeviceToken(ctx context.Context, deviceCode string) (storage.DeviceToken, error) {
	return getDeviceToken(ctx, c, deviceCode)
}

func getDeviceToken(ctx context.Context, q querier, deviceCode string) (a storage.DeviceToken, err error) {
	err = q.QueryRow(`
		select
            status, token, expiry, last_request, poll_interval, code_challenge, code_challenge_method
		from device_token where device_code = $1;
	`, deviceCode).Scan(
		&a.Status, &a.Token, &a.Expiry, &a.LastRequestTime, &a.PollIntervalSeconds, &a.PKCE.CodeChallenge, &a.PKCE.CodeChallengeMethod,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return a, storage.ErrNotFound
		}
		return a, fmt.Errorf("select device token: %w", err)
	}
	a.DeviceCode = deviceCode
	return a, nil
}

func (c *conn) UpdateDeviceToken(ctx context.Context, deviceCode string, updater func(old storage.DeviceToken) (storage.DeviceToken, error)) error {
	return c.execTxWithRetry(ctx, func(tx *trans) error {
		r, err := getDeviceToken(ctx, tx, deviceCode)
		if err != nil {
			return err
		}
		if r, err = updater(r); err != nil {
			return err
		}
		_, err = tx.Exec(`
			update device_token
			set
				status = $1,
				token = $2,
				last_request = $3,
				poll_interval = $4,
				code_challenge = $5,
				code_challenge_method = $6
			where
				device_code = $7
		`,
			r.Status, r.Token, r.LastRequestTime, r.PollIntervalSeconds, r.PKCE.CodeChallenge, r.PKCE.CodeChallengeMethod, r.DeviceCode,
		)
		if err != nil {
			return fmt.Errorf("update device token: %w", err)
		}
		return nil
	})
}
