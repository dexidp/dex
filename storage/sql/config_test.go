package sql

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dexidp/dex/storage"
	"github.com/dexidp/dex/storage/conformance"
)

func withTimeout(t time.Duration, f func()) {
	c := make(chan struct{})
	defer close(c)

	go func() {
		select {
		case <-c:
		case <-time.After(t):
			// Dump a stack trace of the program. Useful for debugging deadlocks.
			buf := make([]byte, 2<<20)
			fmt.Fprintf(os.Stderr, "%s\n", buf[:runtime.Stack(buf, true)])
			panic("test took too long")
		}
	}()

	f()
}

func cleanDB(c *conn) error {
	tables := []string{
		"client", "auth_request", "auth_code",
		"refresh_token", "keys", "password",
	}

	for _, tbl := range tables {
		_, err := c.Exec("delete from " + tbl)
		if err != nil {
			return err
		}
	}
	return nil
}

type opener interface {
	open(logger *slog.Logger) (*conn, error)
}

func testDB(t *testing.T, o opener, withTransactions, withConcurrentTests bool) {
	// t.Fatal has a bad habit of not actually printing the error
	fatal := func(i any) {
		fmt.Fprintln(os.Stdout, i)
		t.Fatal(i)
	}

	newStorage := func(t *testing.T) storage.Storage {
		logger := slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelDebug}))
		conn, err := o.open(logger)
		if err != nil {
			fatal(err)
		}
		if err := cleanDB(conn); err != nil {
			fatal(err)
		}
		return conn
	}
	withTimeout(time.Minute*1, func() {
		conformance.RunTests(t, newStorage)
	})
	t.Run("UserKeysAreExact", func(t *testing.T) { testUserKeysAreExact(t, newStorage(t)) })

	if withTransactions {
		withTimeout(time.Minute*1, func() {
			conformance.RunTransactionTests(t, newStorage)
		})
	}

	if withConcurrentTests {
		withTimeout(time.Minute*1, func() {
			conformance.RunConcurrencyTests(t, newStorage)
		})
	}
}

// testUserKeysAreExact checks that users whose IDs differ only in case, accents
// or trailing spaces do not share a row. It is not a conformance test because etcd
// lowercases these keys.
func testUserKeysAreExact(t *testing.T, s storage.Storage) {
	ctx := t.Context()
	now := time.Now().UTC().Round(time.Millisecond)
	userIDs := []string{"rene", "Rene", "ren\u00e9", "rene "}

	for _, id := range userIDs {
		if err := s.CreateOfflineSessions(ctx, storage.OfflineSessions{
			UserID: id, ConnID: "ldap", Refresh: map[string]*storage.RefreshTokenRef{}, ConnectorData: []byte(id),
		}); err != nil {
			t.Fatalf("create offline session %q: %v", id, err)
		}
		defer s.DeleteOfflineSessions(ctx, id, "ldap")
		if err := s.CreateUserIdentity(ctx, storage.UserIdentity{
			UserID: id, ConnectorID: "ldap", Claims: storage.Claims{UserID: id}, CreatedAt: now, LastLogin: now,
		}); err != nil {
			t.Fatalf("create user identity %q: %v", id, err)
		}
		defer s.DeleteUserIdentity(ctx, id, "ldap")
	}
	for _, id := range userIDs {
		session, err := s.GetOfflineSessions(ctx, id, "ldap")
		if err != nil {
			t.Fatalf("get offline session %q: %v", id, err)
		}
		if got := string(session.ConnectorData); got != id {
			t.Errorf("offline session %q: got data of %q", id, got)
		}
		identity, err := s.GetUserIdentity(ctx, id, "ldap")
		if err != nil {
			t.Fatalf("get user identity %q: %v", id, err)
		}
		if identity.Claims.UserID != id {
			t.Errorf("user identity %q: got claims of %q", id, identity.Claims.UserID)
		}
	}
	if _, err := s.GetOfflineSessions(ctx, "RENE", "ldap"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("get offline session %q: expected not found, got %v", "RENE", err)
	}
}

func getenv(key, defaultVal string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return defaultVal
}

const testPostgresEnv = "DEX_POSTGRES_HOST"

func TestCreateDataSourceName(t *testing.T) {
	testCases := []struct {
		description string
		input       *Postgres
		expected    string
	}{
		{
			description: "with no configuration",
			input:       &Postgres{},
			expected:    "connect_timeout=0 sslmode='verify-full'",
		},
		{
			description: "with typical configuration",
			input: &Postgres{
				NetworkDB: NetworkDB{
					Host:     "1.2.3.4",
					Port:     6543,
					User:     "some-user",
					Password: "some-password",
					Database: "some-db",
				},
			},
			expected: "connect_timeout=0 host='1.2.3.4' port=6543 user='some-user' password='some-password' dbname='some-db' sslmode='verify-full'",
		},
		{
			description: "with unix socket host",
			input: &Postgres{
				NetworkDB: NetworkDB{
					Host: "/var/run/postgres",
				},
				SSL: SSL{
					Mode: "disable",
				},
			},
			expected: "connect_timeout=0 host='/var/run/postgres' sslmode='disable'",
		},
		{
			description: "with tcp host",
			input: &Postgres{
				NetworkDB: NetworkDB{
					Host: "coreos.com",
				},
				SSL: SSL{
					Mode: "disable",
				},
			},
			expected: "connect_timeout=0 host='coreos.com' sslmode='disable'",
		},
		{
			description: "with tcp host:port",
			input: &Postgres{
				NetworkDB: NetworkDB{
					Host: "coreos.com:6543",
				},
			},
			expected: "connect_timeout=0 host='coreos.com' port=6543 sslmode='verify-full'",
		},
		{
			description: "with tcp host and port",
			input: &Postgres{
				NetworkDB: NetworkDB{
					Host: "coreos.com",
					Port: 6543,
				},
			},
			expected: "connect_timeout=0 host='coreos.com' port=6543 sslmode='verify-full'",
		},
		{
			description: "with ssl ca cert",
			input: &Postgres{
				NetworkDB: NetworkDB{
					Host: "coreos.com",
				},
				SSL: SSL{
					Mode:   "verify-ca",
					CAFile: "/some/file/path",
				},
			},
			expected: "connect_timeout=0 host='coreos.com' sslmode='verify-ca' sslrootcert='/some/file/path'",
		},
		{
			description: "with ssl client cert",
			input: &Postgres{
				NetworkDB: NetworkDB{
					Host: "coreos.com",
				},
				SSL: SSL{
					Mode:     "verify-ca",
					CAFile:   "/some/ca/path",
					CertFile: "/some/cert/path",
					KeyFile:  "/some/key/path",
				},
			},
			expected: "connect_timeout=0 host='coreos.com' sslmode='verify-ca' sslrootcert='/some/ca/path' sslcert='/some/cert/path' sslkey='/some/key/path'",
		},
		{
			description: "with funny characters in credentials",
			input: &Postgres{
				NetworkDB: NetworkDB{
					Host:     "coreos.com",
					User:     `some'user\slashed`,
					Password: "some'password!",
				},
			},
			expected: `connect_timeout=0 host='coreos.com' user='some\'user\\slashed' password='some\'password!' sslmode='verify-full'`,
		},
	}

	var actual string
	for _, testCase := range testCases {
		t.Run(testCase.description, func(t *testing.T) {
			actual = testCase.input.createDataSourceName()

			if actual != testCase.expected {
				t.Fatalf("%s != %s", actual, testCase.expected)
			}
		})
	}
}

func TestPostgres(t *testing.T) {
	host := os.Getenv(testPostgresEnv)
	if host == "" {
		t.Skipf("test environment variable %q not set, skipping", testPostgresEnv)
	}

	port := uint64(5432)
	if rawPort := os.Getenv("DEX_POSTGRES_PORT"); rawPort != "" {
		var err error

		port, err = strconv.ParseUint(rawPort, 10, 32)
		if err != nil {
			t.Fatalf("invalid postgres port %q: %s", rawPort, err)
		}
	}

	p := &Postgres{
		NetworkDB: NetworkDB{
			Database:          getenv("DEX_POSTGRES_DATABASE", "postgres"),
			User:              getenv("DEX_POSTGRES_USER", "postgres"),
			Password:          getenv("DEX_POSTGRES_PASSWORD", "postgres"),
			Host:              host,
			Port:              uint16(port),
			ConnectionTimeout: 5,
		},
		SSL: SSL{
			Mode: pgSSLDisable, // Postgres container doesn't support SSL.
		},
	}
	testDB(t, p, true, false)
}

const testMySQLEnv = "DEX_MYSQL_HOST"

func TestMySQL(t *testing.T) {
	host := os.Getenv(testMySQLEnv)
	if host == "" {
		t.Skipf("test environment variable %q not set, skipping", testMySQLEnv)
	}

	port := uint64(3306)
	if rawPort := os.Getenv("DEX_MYSQL_PORT"); rawPort != "" {
		var err error

		port, err = strconv.ParseUint(rawPort, 10, 32)
		if err != nil {
			t.Fatalf("invalid mysql port %q: %s", rawPort, err)
		}
	}

	s := &MySQL{
		NetworkDB: NetworkDB{
			Database:          getenv("DEX_MYSQL_DATABASE", "mysql"),
			User:              getenv("DEX_MYSQL_USER", "mysql"),
			Password:          getenv("DEX_MYSQL_PASSWORD", "mysql"),
			Host:              host,
			Port:              uint16(port),
			ConnectionTimeout: 5,
		},
		SSL: SSL{
			Mode: mysqlSSLFalse,
		},
		params: map[string]string{
			"innodb_lock_wait_timeout": "3",
		},
	}
	testDB(t, s, true, false)
	t.Run("KeyMigration", func(t *testing.T) { testMySQLKeyMigration(t, *s, "latin1", "") })
	t.Run("KeyMigrationBinary", func(t *testing.T) { testMySQLKeyMigration(t, *s, "utf8mb4 collate utf8mb4_bin", "") })
	t.Run("KeyMigrationMixed", func(t *testing.T) {
		testMySQLKeyMigration(t, *s, "utf8mb4 collate utf8mb4_unicode_ci", "utf8mb4_general_ci")
	})
}

const testMySQL8Env = "DEX_MYSQL8_HOST"

func TestMySQL8(t *testing.T) {
	host := os.Getenv(testMySQL8Env)
	if host == "" {
		t.Skipf("test environment variable %q not set, skipping", testMySQL8Env)
	}

	port := uint64(3306)
	if rawPort := os.Getenv("DEX_MYSQL8_PORT"); rawPort != "" {
		var err error

		port, err = strconv.ParseUint(rawPort, 10, 32)
		if err != nil {
			t.Fatalf("invalid mysql port %q: %s", rawPort, err)
		}
	}

	s := &MySQL{
		NetworkDB: NetworkDB{
			Database:          getenv("DEX_MYSQL8_DATABASE", "mysql"),
			User:              getenv("DEX_MYSQL8_USER", "mysql"),
			Password:          getenv("DEX_MYSQL8_PASSWORD", "mysql"),
			Host:              host,
			Port:              uint16(port),
			ConnectionTimeout: 5,
		},
		SSL: SSL{
			Mode: mysqlSSLFalse,
		},
		params: map[string]string{
			"innodb_lock_wait_timeout": "3",
		},
	}
	testDB(t, s, true, false)
	t.Run("KeyMigration", func(t *testing.T) { testMySQLKeyMigration(t, *s, "latin1", "") })
	t.Run("KeyMigrationBinary", func(t *testing.T) { testMySQLKeyMigration(t, *s, "utf8mb4 collate utf8mb4_bin", "") })
	t.Run("KeyMigrationMixed", func(t *testing.T) {
		testMySQLKeyMigration(t, *s, "utf8mb4 collate utf8mb4_unicode_ci", "utf8mb4_general_ci")
	})
}

// testMySQLKeyMigration checks that the migration to binary keys keeps the rows
// wherever a previous attempt was interrupted. If tableCollation is set, the older
// tables use it instead of the default of the database.
func testMySQLKeyMigration(t *testing.T, s MySQL, charset, tableCollation string) {
	ctx := t.Context()
	logger := slog.New(slog.DiscardHandler)
	const database, userID = "dex_key_migration", "ren\u00e9"

	admin, err := s.open(logger)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	defer admin.Exec("drop database if exists " + database)
	for _, stmt := range []string{"drop database if exists " + database, "create database " + database + " character set " + charset} {
		if _, err := admin.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}

	last := slices.IndexFunc(migrations, func(m migration) bool {
		return m.flavor == &flavorMySQL && strings.Contains(strings.Join(m.stmts, ""), "varbinary")
	})
	all := migrations
	migrations = all[:last]
	s.Database = database
	old, err := s.open(logger)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()

	// "LDAP" is another spelling of "ldap", or with a binary collation another connector.
	conns := map[string]string{"LDAP": "ldap"}
	if tableCollation != "" {
		for _, table := range []string{"connector", "offline_session", "refresh_token"} {
			if _, err := old.Exec("alter table " + table + " convert to character set utf8mb4 collate " + tableCollation); err != nil {
				t.Fatal(err)
			}
		}
	}
	if strings.HasSuffix(charset, "_bin") {
		conns = map[string]string{"LDAP": "LDAP", "ldap": "ldap"}
	}
	now := time.Now().UTC().Round(time.Millisecond)
	for stored, connID := range conns {
		if err := old.CreateConnector(ctx, storage.Connector{ID: connID, Type: "ldap", Name: connID}); err != nil {
			t.Fatal(err)
		}
		if err := old.CreateUserIdentity(ctx, storage.UserIdentity{UserID: userID, ConnectorID: stored, CreatedAt: now, LastLogin: now}); err != nil {
			t.Fatal(err)
		}
		if err := old.CreateOfflineSessions(ctx, storage.OfflineSessions{UserID: userID, ConnID: stored, ConnectorData: []byte(connID)}); err != nil {
			t.Fatal(err)
		}
	}

	stmts := all[last].stmts
	for n := range stmts {
		err := old.ExecTx(func(tx *trans) error {
			for _, stmt := range stmts[:n] {
				if _, err := tx.Exec(stmt); err != nil {
					return fmt.Errorf("%s: %v", stmt, err)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("attempt interrupted after %d statements: %v", n, err)
		}
	}

	migrated, err := s.open(logger)
	if err != nil {
		t.Fatal(err)
	}
	defer migrated.Close()
	for _, connID := range conns {
		if _, err := migrated.GetUserIdentity(ctx, userID, connID); err != nil {
			t.Errorf("get user identity of %q: %v", connID, err)
		}
		if session, err := migrated.GetOfflineSessions(ctx, userID, connID); err != nil {
			t.Errorf("get offline session of %q: %v", connID, err)
		} else if got := string(session.ConnectorData); got != connID {
			t.Errorf("offline session of %q: got data of %q", connID, got)
		}
	}
}
