package sql

import (
	"database/sql"
	"fmt"
	"slices"
)

func (c *conn) migrate() (int, error) {
	_, err := c.Exec(`
		create table if not exists migrations (
			num integer not null,
			at timestamptz not null
		);
	`)
	if err != nil {
		return 0, fmt.Errorf("creating migration table: %v", err)
	}

	i := 0
	done := false

	var flavorMigrations []migration
	for _, m := range migrations {
		if m.flavor == nil || m.flavor == c.flavor {
			flavorMigrations = append(flavorMigrations, m)
		}
	}

	for {
		err := c.ExecTx(func(tx *trans) error {
			// Within a transaction, perform a single migration.
			var (
				num sql.NullInt64
				n   int
			)
			if err := tx.QueryRow(`select max(num) from migrations;`).Scan(&num); err != nil {
				return fmt.Errorf("select max migration: %v", err)
			}
			if num.Valid {
				n = int(num.Int64)
			}
			if n >= len(flavorMigrations) {
				done = true
				return nil
			}

			migrationNum := n + 1
			m := flavorMigrations[n]
			for i := range m.stmts {
				if _, err := tx.Exec(m.stmts[i]); err != nil {
					return fmt.Errorf("migration %d statement %d failed: %v", migrationNum, i+1, err)
				}
			}

			q := `insert into migrations (num, at) values ($1, now());`
			if _, err := tx.Exec(q, migrationNum); err != nil {
				return fmt.Errorf("update migration table: %v", err)
			}
			return nil
		})
		if err != nil {
			return i, err
		}
		if done {
			break
		}
		i++
	}

	return i, nil
}

type migration struct {
	stmts []string

	// If flavor is nil the migration will take place for all database backend flavors.
	// If specified, only for that corresponding flavor, in that case stmts can be written
	// in the specific SQL dialect.
	flavor *flavor
}

// All SQL flavors share migration strategies.
var migrations = []migration{
	{
		stmts: []string{
			`
			create table client (
				id text not null primary key,
				secret text not null,
				redirect_uris bytea not null, -- JSON array of strings
				trusted_peers bytea not null, -- JSON array of strings
				public boolean not null,
				name text not null,
				logo_url text not null
			);`,
			`
			create table auth_request (
				id text not null primary key,
				client_id text not null,
				response_types bytea not null, -- JSON array of strings
				scopes bytea not null,         -- JSON array of strings
				redirect_uri text not null,
				nonce text not null,
				state text not null,
				force_approval_prompt boolean not null,

				logged_in boolean not null,

				claims_user_id text not null,
				claims_username text not null,
				claims_email text not null,
				claims_email_verified boolean not null,
				claims_groups bytea not null, -- JSON array of strings

				connector_id text not null,
				connector_data bytea,

				expiry timestamptz not null
			);`,
			`
			create table auth_code (
				id text not null primary key,
				client_id text not null,
				scopes bytea not null, -- JSON array of strings
				nonce text not null,
				redirect_uri text not null,

				claims_user_id text not null,
				claims_username text not null,
				claims_email text not null,
				claims_email_verified boolean not null,
				claims_groups bytea not null, -- JSON array of strings

				connector_id text not null,
				connector_data bytea,

				expiry timestamptz not null
			);`,
			`
			create table refresh_token (
				id text not null primary key,
				client_id text not null,
				scopes bytea not null, -- JSON array of strings
				nonce text not null,

				claims_user_id text not null,
				claims_username text not null,
				claims_email text not null,
				claims_email_verified boolean not null,
				claims_groups bytea not null, -- JSON array of strings

				connector_id text not null,
				connector_data bytea
			);`,
			`
			create table password (
				email text not null primary key,
				hash bytea not null,
				username text not null,
				user_id text not null
			);`,
			`
			-- keys is a weird table because we only ever expect there to be a single row
			create table keys (
				id text not null primary key,
				verification_keys bytea not null, -- JSON array
				signing_key bytea not null,       -- JSON object
				signing_key_pub bytea not null,   -- JSON object
				next_rotation timestamptz not null
			);`,
		},
	},
	{
		stmts: []string{
			`
			alter table refresh_token
				add column token text not null default '';`,
			`
			alter table refresh_token
				add column created_at timestamptz not null default '0001-01-01 00:00:00 UTC';`,
			`
			alter table refresh_token
				add column last_used timestamptz not null default '0001-01-01 00:00:00 UTC';`,
		},
	},
	{
		stmts: []string{
			`
			create table offline_session (
				user_id text not null,
				conn_id text not null,
				refresh bytea not null,
				PRIMARY KEY (user_id, conn_id)
			);`,
		},
	},
	{
		stmts: []string{
			`
			create table connector (
				id text not null primary key,
				type text not null,
				name text not null,
				resource_version text not null,
				config bytea
			);`,
		},
	},
	{
		stmts: []string{
			`
			alter table auth_code
				add column claims_preferred_username text not null default '';`,
			`
			alter table auth_request
				add column claims_preferred_username text not null default '';`,
			`
			alter table refresh_token
				add column claims_preferred_username text not null default '';`,
		},
	},
	{
		stmts: []string{
			`
			alter table offline_session
				add column connector_data bytea;
			`,
		},
	},
	{
		stmts: []string{
			`
			alter table auth_request
				modify column state varchar(4096);
			`,
		},
		flavor: &flavorMySQL,
	},
	{
		stmts: []string{
			`
			create table device_request (
				user_code text not null primary key,
				device_code text not null,
				client_id text not null,
				client_secret text ,
				scopes bytea not null, -- JSON array of strings
				expiry timestamptz not null
			);`,
			`
			create table device_token (
				device_code text not null primary key,
				status text not null,
				token bytea,
				expiry timestamptz not null,
				last_request timestamptz not null,
                poll_interval integer not null
			);`,
		},
	},
	{
		stmts: []string{
			`
			alter table auth_request
				add column code_challenge text not null default '';`,
			`
			alter table auth_request
				add column code_challenge_method text not null default '';`,
			`
			alter table auth_code
				add column code_challenge text not null default '';`,
			`
			alter table auth_code
				add column code_challenge_method text not null default '';`,
		},
	},
	{
		stmts: []string{
			`
			alter table refresh_token
				add column obsolete_token text default '';`,
		},
	},
	{
		stmts: []string{
			`
			alter table device_token
				add column code_challenge text not null default '';`,
			`
			alter table device_token
				add column code_challenge_method text not null default '';`,
		},
	},
	{
		stmts: []string{
			`
			alter table auth_request
				add column hmac_key bytea;`,
		},
	},
	{
		stmts: []string{
			`
			alter table password
				add column preferred_username text not null default '';`,
			`
			alter table password
				add column groups bytea not null default convert_to('[]', 'UTF8');`,
		},
		flavor: &flavorPostgres,
	},
	{
		stmts: []string{
			`
			alter table password
				add column preferred_username text not null default '';`,
			`
			alter table password
				add column groups bytea not null default '[]';`,
		},
		flavor: &flavorSQLite3,
	},
	{
		stmts: []string{
			`
			alter table password
				add column preferred_username text not null default '';`,
			`
			alter table password
				add column groups bytea;`,
			`
			update password
				set groups = '[]'
				where groups is null;`,
			`
			alter table password
				modify column groups bytea not null;`,
		},
		flavor: &flavorMySQL,
	},
	// Migration for adding name and email_verified to password table (Postgres)
	{
		stmts: []string{
			`
			alter table password
				add column name text not null default '';`,
			`
			alter table password
				add column email_verified boolean;`,
		},
		flavor: &flavorPostgres,
	},
	// Migration for adding name and email_verified to password table (SQLite3)
	{
		stmts: []string{
			`
			alter table password
				add column name text not null default '';`,
			`
			alter table password
				add column email_verified boolean;`,
		},
		flavor: &flavorSQLite3,
	},
	// Migration for adding name and email_verified to password table (MySQL)
	{
		stmts: []string{
			`
			alter table password
				add column name text not null default '';`,
			`
			alter table password
				add column email_verified boolean;`,
		},
		flavor: &flavorMySQL,
	},
	{
		stmts: []string{
			`
			alter table connector
				add column grant_types bytea;`,
		},
	},
	// Migration for adding allowed_connectors to client table
	{
		stmts: []string{
			`
			alter table client
				add column allowed_connectors bytea;`,
		},
	},
	{
		stmts: []string{
			`
			create table user_identity (
				user_id text not null,
				connector_id text not null,
				claims_user_id text not null,
				claims_username text not null,
				claims_preferred_username text not null default '',
				claims_email text not null,
				claims_email_verified boolean not null,
				claims_groups bytea not null,
				consents bytea not null,
				created_at timestamptz not null,
				last_login timestamptz not null,
				blocked_until timestamptz not null,
				PRIMARY KEY (user_id, connector_id)
			);`,
		},
	},
	{
		stmts: []string{
			`
			create table auth_session (
				user_id text not null,
				connector_id text not null,
				nonce text not null default '',
				client_states bytea not null,
				created_at timestamptz not null,
				last_activity timestamptz not null,
				ip_address text not null default '',
				user_agent text not null default '',
				PRIMARY KEY (user_id, connector_id)
			);`,
		},
	},
	{
		stmts: []string{
			`
			alter table auth_request
				add column mfa_validated boolean not null default false;`,
			`
			alter table user_identity
				add column mfa_secrets bytea;`,
			`
			alter table client
				add column mfa_chain bytea;`,
			`alter table auth_request add column prompt text not null default '';`,
			`alter table auth_request add column max_age integer not null default -1;`,
			`alter table auth_request add column auth_time timestamptz not null default '1970-01-01 00:00:00';`,
			`alter table auth_code add column auth_time timestamptz not null default '1970-01-01 00:00:00';`,
		},
	},
	{
		stmts: []string{
			`
			alter table auth_session
				add column absolute_expiry timestamptz not null default '1970-01-01 00:00:00';`,
			`
			alter table auth_session
				add column idle_expiry timestamptz not null default '1970-01-01 00:00:00';`,
			`alter table client add column post_logout_redirect_uris bytea;`,
			`alter table auth_session add column logout_state bytea;`,
		},
	},
	{
		stmts: []string{
			`alter table auth_request add column webauthn_session_data bytea;`,
			`alter table user_identity add column webauthn_credentials bytea;`,
		},
	},
	{
		stmts: []string{
			`
			alter table client
				add column sso_shared_with bytea;`,
		},
	},
	{
		stmts: []string{
			`
			alter table client
				add column backchannel_logout_uri text not null default '';`,
			`
			alter table client
				add column refresh_token_lifetime text not null default '';`,
		},
	},
	{
		// A session is keyed by its own id now, not by the user and connector it
		// belongs to, so the table is rebuilt rather than altered: the primary key
		// changes and the nonce is replaced by a secret the cookie carries.
		//
		// Rebuilt and not edited in place further up, because migrations are applied
		// by number and never re-read: a database that already ran that step would
		// otherwise never see these columns. Signed-in users are signed out once,
		// which is what an unreleased session feature costs to reshape.
		stmts: []string{
			`drop table if exists auth_session;`,
			`
			create table auth_session (
				id text not null primary key,
				secret text not null default '',
				user_id text not null,
				connector_id text not null,
				client_states bytea not null,
				created_at timestamptz not null,
				last_activity timestamptz not null,
				ip_address text not null default '',
				user_agent text not null default '',
				absolute_expiry timestamptz not null default '1970-01-01 00:00:00',
				idle_expiry timestamptz not null default '1970-01-01 00:00:00',
				logout_state bytea
			);`,
			`create index auth_session_user_idx on auth_session (user_id, connector_id);`,
			`alter table auth_code add column session_id text not null default '';`,
		},
	},
	{
		stmts: []string{
			`alter table auth_session add column connector_data bytea;`,
		},
	},
	{
		stmts: []string{
			`alter table client add column client_credentials_claims bytea;`,
		},
	},
	{
		stmts: []string{
			`alter table connector add column expiry bytea;`,
		},
	},
	{
		stmts: []string{
			`alter table client add column grant_types bytea;`,
		},
	},
	{
		stmts: []string{
			`alter table refresh_token add column rotation bytea;`,
		},
	},
	{
		stmts: []string{
			`alter table client add column initiate_login_uri text not null default '';`,
		},
	},
	{
		stmts: []string{
			`alter table keys add column id_tokens_valid_for bigint not null default 0;`,
		},
	},
	{
		// The default MySQL collation ignores case and accents, so users whose IDs
		// differ only in those shared one row. Compare the keys byte by byte. A binary
		// collation would not do: it ignores trailing spaces.
		//
		// MySQL commits before each ALTER, so an interrupted migration starts over on
		// partly converted tables. Every statement here is safe to repeat.
		stmts: slices.Concat(
			// Rows may hold another spelling of the connector ID. Take the
			// connector's own while they still compare equal.
			mysqlConnectorSpelling("offline_session", "conn_id"),
			mysqlConnectorSpelling("user_identity", "connector_id"),
			mysqlConnectorSpelling("auth_session", "connector_id"),
			mysqlConnectorSpelling("refresh_token", "connector_id"),
			[]string{
				// Strict mode refuses to copy zero dates written without it.
				`update user_identity set blocked_until = '1970-01-01' where blocked_until < '1000-01-01';`,
			},
			mysqlExactKeys("offline_session", "user_id", "conn_id"),
			mysqlExactKeys("user_identity", "user_id", "connector_id"),
			mysqlExactKeys("auth_session", "user_id", "connector_id"),
			mysqlExactKeys("connector", "id"),
		),
		flavor: &flavorMySQL,
	},
	{
		stmts: []string{
			`alter table client add column default_scopes bytea;`,
		},
	},
	{
		stmts: []string{
			`alter table client add column expiry bytea;`,
		},
	},
}

// mysqlConnectorSpelling compares with the collation of connector.id, so connectors
// that the database already keeps apart, like "ldap" and "LDAP", stay apart. The
// collation is named because MySQL refuses to compare columns that have different
// ones, which happens when tables were created under different database defaults.
// A row whose new key is already taken keeps its spelling.
func mysqlConnectorSpelling(table, column string) []string {
	return mysqlPrepared(fmt.Sprintf(`select if(character_set_name is null, 'do 0', concat(
				'update ignore %[1]s x join connector c on convert(x.%[2]s using ', character_set_name, ') collate ', collation_name, ' = c.id set x.%[2]s = c.id'))
			from information_schema.columns
			where table_schema = database() and table_name = 'connector' and column_name = 'id'`, table, column))
}

// mysqlPrepared returns the statements that run the statement selected by query.
func mysqlPrepared(query string) []string {
	return []string{
		"set @dex_stmt = (" + query + ");",
		`prepare dex_stmt from @dex_stmt;`,
		`execute dex_stmt;`,
		`deallocate prepare dex_stmt;`,
	}
}

// mysqlExactKeys returns the statements that turn key columns into varbinary. The
// change to varbinary keeps the stored bytes and the connection sends UTF-8, so
// columns in another charset become utf8mb4 first. Columns that are already UTF-8
// or binary skip that step: the new collation could make two of their keys equal.
// Tables created before MySQL 5.7 need the dynamic row format for keys of this size.
func mysqlExactKeys(table string, columns ...string) []string {
	alter := func(columnType string) string {
		stmt := "alter table " + table + " row_format=dynamic"
		for _, column := range columns {
			stmt += ", modify column " + column + " " + columnType + " not null"
		}
		return stmt
	}
	return append(
		mysqlPrepared(fmt.Sprintf(`select if(character_set_name is null or character_set_name like 'utf8%%', 'do 0', '%s')
			from information_schema.columns
			where table_schema = database() and table_name = '%s' and column_name = '%s'`,
			alter("varchar(384) character set utf8mb4 collate utf8mb4_bin"), table, columns[0])),
		alter("varbinary(1536)")+";",
	)
}
