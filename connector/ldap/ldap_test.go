package ldap

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-ldap/ldap/v3"
	"github.com/kylelemons/godebug/pretty"

	"github.com/dexidp/dex/connector"
)

// connectionMethod indicates how the test should connect to the LDAP server.
type connectionMethod int32

const (
	connectStartTLS connectionMethod = iota
	connectLDAPS
	connectLDAP
	connectInsecureSkipVerify
	connectFailover
)

// subtest is a login test against a given schema.
type subtest struct {
	// Name of the sub-test.
	name string

	// Password credentials, and if the connector should request
	// groups as well.
	username string
	password string
	groups   bool

	// Expected result of the login.
	wantErr   bool
	wantBadPW bool
	want      connector.Identity
}

func TestQuery(t *testing.T) {
	c := &Config{}
	c.UserSearch.BaseDN = "ou=People,ou=TestQuery,dc=example,dc=org"
	c.UserSearch.NameAttr = "cn"
	c.UserSearch.EmailAttr = "mail"
	c.UserSearch.IDAttr = "DN"
	c.UserSearch.Username = UsernameAttributes{"cn"}

	tests := []subtest{
		{
			name:     "validpassword",
			username: "jane",
			password: "foo",
			want: connector.Identity{
				UserID:        "cn=jane,ou=People,ou=TestQuery,dc=example,dc=org",
				Username:      "jane",
				Email:         "janedoe@example.com",
				EmailVerified: true,
			},
		},
		{
			name:     "validpassword2",
			username: "john",
			password: "bar",
			want: connector.Identity{
				UserID:        "cn=john,ou=People,ou=TestQuery,dc=example,dc=org",
				Username:      "john",
				Email:         "johndoe@example.com",
				EmailVerified: true,
			},
		},
		{
			name:      "invalidpassword",
			username:  "jane",
			password:  "badpassword",
			wantBadPW: true,
		},
		{
			name:      "invaliduser",
			username:  "idontexist",
			password:  "foo",
			wantBadPW: true, // Want invalid password, not a query error.
		},
		{
			name:      "invalid wildcard username",
			username:  "a*", // wildcard query is not allowed
			password:  "foo",
			wantBadPW: true, // Want invalid password, not a query error.
		},
		{
			name:      "invalid wildcard password",
			username:  "john",
			password:  "*",  // wildcard password is not allowed
			wantBadPW: true, // Want invalid password, not a query error.
		},
	}

	runTests(t, connectLDAP, c, tests)
}

func TestQueryWithEmailSuffix(t *testing.T) {
	c := &Config{}
	c.UserSearch.BaseDN = "ou=People,ou=TestQueryWithEmailSuffix,dc=example,dc=org"
	c.UserSearch.NameAttr = "cn"
	c.UserSearch.EmailSuffix = "test.example.com"
	c.UserSearch.IDAttr = "DN"
	c.UserSearch.Username = UsernameAttributes{"cn"}

	tests := []subtest{
		{
			name:     "ignoremailattr",
			username: "jane",
			password: "foo",
			want: connector.Identity{
				UserID:        "cn=jane,ou=People,ou=TestQueryWithEmailSuffix,dc=example,dc=org",
				Username:      "jane",
				Email:         "jane@test.example.com",
				EmailVerified: true,
			},
		},
		{
			name:     "nomailattr",
			username: "john",
			password: "bar",
			want: connector.Identity{
				UserID:        "cn=john,ou=People,ou=TestQueryWithEmailSuffix,dc=example,dc=org",
				Username:      "john",
				Email:         "john@test.example.com",
				EmailVerified: true,
			},
		},
	}

	runTests(t, connectLDAP, c, tests)
}

func TestUserFilter(t *testing.T) {
	c := &Config{}
	c.UserSearch.BaseDN = "ou=TestUserFilter,dc=example,dc=org"
	c.UserSearch.NameAttr = "cn"
	c.UserSearch.EmailAttr = "mail"
	c.UserSearch.IDAttr = "DN"
	c.UserSearch.Username = UsernameAttributes{"cn"}
	c.UserSearch.Filter = "(ou:dn:=Seattle)"

	tests := []subtest{
		{
			name:     "validpassword",
			username: "jane",
			password: "foo",
			want: connector.Identity{
				UserID:        "cn=jane,ou=People,ou=Seattle,ou=TestUserFilter,dc=example,dc=org",
				Username:      "jane",
				Email:         "janedoe@example.com",
				EmailVerified: true,
			},
		},
		{
			name:     "validpassword2",
			username: "john",
			password: "bar",
			want: connector.Identity{
				UserID:        "cn=john,ou=People,ou=Seattle,ou=TestUserFilter,dc=example,dc=org",
				Username:      "john",
				Email:         "johndoe@example.com",
				EmailVerified: true,
			},
		},
		{
			name:      "invalidpassword",
			username:  "jane",
			password:  "badpassword",
			wantBadPW: true,
		},
		{
			name:      "invaliduser",
			username:  "idontexist",
			password:  "foo",
			wantBadPW: true, // Want invalid password, not a query error.
		},
	}

	runTests(t, connectLDAP, c, tests)
}

func TestUsernameWithMultipleAttributes(t *testing.T) {
	c := &Config{}
	c.UserSearch.BaseDN = "ou=TestUsernameWithMultipleAttributes,dc=example,dc=org"
	c.UserSearch.NameAttr = "cn"
	c.UserSearch.EmailAttr = "mail"
	c.UserSearch.IDAttr = "DN"
	c.UserSearch.Username = UsernameAttributes{"cn", "mail"}
	c.UserSearch.Filter = "(ou:dn:=Seattle)"

	tests := []subtest{
		{
			name:     "cn",
			username: "jane",
			password: "foo",
			want: connector.Identity{
				UserID:        "cn=jane,ou=People,ou=Seattle,ou=TestUsernameWithMultipleAttributes,dc=example,dc=org",
				Username:      "jane",
				Email:         "janedoe@example.com",
				EmailVerified: true,
			},
		},
		{
			name:     "mail",
			username: "janedoe@example.com",
			password: "foo",
			want: connector.Identity{
				UserID:        "cn=jane,ou=People,ou=Seattle,ou=TestUsernameWithMultipleAttributes,dc=example,dc=org",
				Username:      "jane",
				Email:         "janedoe@example.com",
				EmailVerified: true,
			},
		},
	}

	runTests(t, connectLDAP, c, tests)
}

func TestUsernameWithSpecialCharacters(t *testing.T) {
	c := &Config{}
	c.UserSearch.BaseDN = "ou=TestUsernameWithSpecialCharacters,dc=example,dc=org"
	c.UserSearch.NameAttr = "cn"
	c.UserSearch.EmailAttr = "mail"
	c.UserSearch.IDAttr = "DN"
	c.UserSearch.Username = UsernameAttributes{"uid"}

	tests := []subtest{
		{
			name:     "non-ascii",
			username: "jürgen",
			password: "foo",
			want: connector.Identity{
				UserID:        "cn=juergen,ou=TestUsernameWithSpecialCharacters,dc=example,dc=org",
				Username:      "juergen",
				Email:         "juergen@example.com",
				EmailVerified: true,
			},
		},
		{
			name:     "filter characters",
			username: `EXAMPLE\jane (ops)*`,
			password: "foo",
			want: connector.Identity{
				UserID:        "cn=jane,ou=TestUsernameWithSpecialCharacters,dc=example,dc=org",
				Username:      "jane",
				Email:         "janedoe@example.com",
				EmailVerified: true,
			},
		},
		{
			name:      "wildcard",
			username:  "j*rgen",
			password:  "foo",
			wantBadPW: true,
		},
		{
			name:      "escaped non-ascii",
			username:  `j\c3\bcrgen`,
			password:  "foo",
			wantBadPW: true,
		},
		{
			name:      "filter injection",
			username:  "x)(uid=*",
			password:  "foo",
			wantBadPW: true,
		},
	}

	runTests(t, connectLDAP, c, tests)
}

func TestGroupQuery(t *testing.T) {
	c := &Config{}
	c.UserSearch.BaseDN = "ou=People,ou=TestGroupQuery,dc=example,dc=org"
	c.UserSearch.NameAttr = "cn"
	c.UserSearch.EmailAttr = "mail"
	c.UserSearch.IDAttr = "DN"
	c.UserSearch.Username = UsernameAttributes{"cn"}
	c.GroupSearch.BaseDN = "ou=Groups,ou=TestGroupQuery,dc=example,dc=org"
	c.GroupSearch.UserMatchers = []UserMatcher{
		{
			UserAttr:  "DN",
			GroupAttr: "member",
		},
	}
	c.GroupSearch.NameAttr = "cn"

	tests := []subtest{
		{
			name:     "validpassword",
			username: "jane",
			password: "foo",
			groups:   true,
			want: connector.Identity{
				UserID:        "cn=jane,ou=People,ou=TestGroupQuery,dc=example,dc=org",
				Username:      "jane",
				Email:         "janedoe@example.com",
				EmailVerified: true,
				Groups:        []string{"admins", "developers"},
			},
		},
		{
			name:     "validpassword2",
			username: "john",
			password: "bar",
			groups:   true,
			want: connector.Identity{
				UserID:        "cn=john,ou=People,ou=TestGroupQuery,dc=example,dc=org",
				Username:      "john",
				Email:         "johndoe@example.com",
				EmailVerified: true,
				Groups:        []string{"admins"},
			},
		},
	}

	runTests(t, connectLDAP, c, tests)
}

func TestGroupsOnUserEntity(t *testing.T) {
	c := &Config{}
	c.UserSearch.BaseDN = "ou=People,ou=TestGroupsOnUserEntity,dc=example,dc=org"
	c.UserSearch.NameAttr = "cn"
	c.UserSearch.EmailAttr = "mail"
	c.UserSearch.IDAttr = "DN"
	c.UserSearch.Username = UsernameAttributes{"cn"}
	c.GroupSearch.BaseDN = "ou=Groups,ou=TestGroupsOnUserEntity,dc=example,dc=org"
	c.GroupSearch.UserMatchers = []UserMatcher{
		{
			UserAttr:  "departmentNumber",
			GroupAttr: "gidNumber",
		},
	}
	c.GroupSearch.NameAttr = "cn"
	tests := []subtest{
		{
			name:     "validpassword",
			username: "jane",
			password: "foo",
			groups:   true,
			want: connector.Identity{
				UserID:        "cn=jane,ou=People,ou=TestGroupsOnUserEntity,dc=example,dc=org",
				Username:      "jane",
				Email:         "janedoe@example.com",
				EmailVerified: true,
				Groups:        []string{"admins", "developers"},
			},
		},
		{
			name:     "validpassword2",
			username: "john",
			password: "bar",
			groups:   true,
			want: connector.Identity{
				UserID:        "cn=john,ou=People,ou=TestGroupsOnUserEntity,dc=example,dc=org",
				Username:      "john",
				Email:         "johndoe@example.com",
				EmailVerified: true,
				Groups:        []string{"admins", "designers"},
			},
		},
	}
	runTests(t, connectLDAP, c, tests)
}

func TestGroupFilter(t *testing.T) {
	c := &Config{}
	c.UserSearch.BaseDN = "ou=People,ou=TestGroupFilter,dc=example,dc=org"
	c.UserSearch.NameAttr = "cn"
	c.UserSearch.EmailAttr = "mail"
	c.UserSearch.IDAttr = "DN"
	c.UserSearch.Username = UsernameAttributes{"cn"}
	c.GroupSearch.BaseDN = "ou=TestGroupFilter,dc=example,dc=org"
	c.GroupSearch.UserMatchers = []UserMatcher{
		{
			UserAttr:  "dn",
			GroupAttr: "member",
		},
	}
	c.GroupSearch.NameAttr = "cn"
	c.GroupSearch.Filter = "(ou:dn:=Seattle)" // ignore other groups

	tests := []subtest{
		{
			name:     "validpassword",
			username: "jane",
			password: "foo",
			groups:   true,
			want: connector.Identity{
				UserID:        "cn=jane,ou=People,ou=TestGroupFilter,dc=example,dc=org",
				Username:      "jane",
				Email:         "janedoe@example.com",
				EmailVerified: true,
				Groups:        []string{"admins", "developers"},
			},
		},
		{
			name:     "validpassword2",
			username: "john",
			password: "bar",
			groups:   true,
			want: connector.Identity{
				UserID:        "cn=john,ou=People,ou=TestGroupFilter,dc=example,dc=org",
				Username:      "john",
				Email:         "johndoe@example.com",
				EmailVerified: true,
				Groups:        []string{"admins"},
			},
		},
	}

	runTests(t, connectLDAP, c, tests)
}

func TestGroupToUserMatchers(t *testing.T) {
	c := &Config{}
	c.UserSearch.BaseDN = "ou=People,ou=TestGroupToUserMatchers,dc=example,dc=org"
	c.UserSearch.NameAttr = "cn"
	c.UserSearch.EmailAttr = "mail"
	c.UserSearch.IDAttr = "DN"
	c.UserSearch.Username = UsernameAttributes{"cn"}
	c.GroupSearch.BaseDN = "ou=TestGroupToUserMatchers,dc=example,dc=org"
	c.GroupSearch.UserMatchers = []UserMatcher{
		{
			UserAttr:  "DN",
			GroupAttr: "member",
		},
		{
			UserAttr:  "uid",
			GroupAttr: "memberUid",
		},
	}
	c.GroupSearch.NameAttr = "cn"
	c.GroupSearch.Filter = "(|(objectClass=posixGroup)(objectClass=groupOfNames))" // search all group types

	tests := []subtest{
		{
			name:     "validpassword",
			username: "jane",
			password: "foo",
			groups:   true,
			want: connector.Identity{
				UserID:        "cn=jane,ou=People,ou=TestGroupToUserMatchers,dc=example,dc=org",
				Username:      "jane",
				Email:         "janedoe@example.com",
				EmailVerified: true,
				Groups:        []string{"admins", "developers", "frontend"},
			},
		},
		{
			name:     "validpassword2",
			username: "john",
			password: "bar",
			groups:   true,
			want: connector.Identity{
				UserID:        "cn=john,ou=People,ou=TestGroupToUserMatchers,dc=example,dc=org",
				Username:      "john",
				Email:         "johndoe@example.com",
				EmailVerified: true,
				Groups:        []string{"admins", "qa", "logger"},
			},
		},
	}

	runTests(t, connectLDAP, c, tests)
}

// Test deprecated group to user matching implementation
// which was left for backward compatibility.
// See "Config.GroupSearch.UserMatchers" comments for the details
func TestDeprecatedGroupToUserMatcher(t *testing.T) {
	c := &Config{}
	c.UserSearch.BaseDN = "ou=People,ou=TestDeprecatedGroupToUserMatcher,dc=example,dc=org"
	c.UserSearch.NameAttr = "cn"
	c.UserSearch.EmailAttr = "mail"
	c.UserSearch.IDAttr = "DN"
	c.UserSearch.Username = UsernameAttributes{"cn"}
	c.GroupSearch.BaseDN = "ou=TestDeprecatedGroupToUserMatcher,dc=example,dc=org"
	c.GroupSearch.UserAttr = "DN"
	c.GroupSearch.GroupAttr = "member"
	c.GroupSearch.NameAttr = "cn"
	c.GroupSearch.Filter = "(ou:dn:=Seattle)" // ignore other groups

	tests := []subtest{
		{
			name:     "validpassword",
			username: "jane",
			password: "foo",
			groups:   true,
			want: connector.Identity{
				UserID:        "cn=jane,ou=People,ou=TestDeprecatedGroupToUserMatcher,dc=example,dc=org",
				Username:      "jane",
				Email:         "janedoe@example.com",
				EmailVerified: true,
				Groups:        []string{"admins", "developers"},
			},
		},
		{
			name:     "validpassword2",
			username: "john",
			password: "bar",
			groups:   true,
			want: connector.Identity{
				UserID:        "cn=john,ou=People,ou=TestDeprecatedGroupToUserMatcher,dc=example,dc=org",
				Username:      "john",
				Email:         "johndoe@example.com",
				EmailVerified: true,
				Groups:        []string{"admins"},
			},
		},
	}

	runTests(t, connectLDAP, c, tests)
}

func TestStartTLS(t *testing.T) {
	c := &Config{}
	c.UserSearch.BaseDN = "ou=People,ou=TestStartTLS,dc=example,dc=org"
	c.UserSearch.NameAttr = "cn"
	c.UserSearch.EmailAttr = "mail"
	c.UserSearch.IDAttr = "DN"
	c.UserSearch.Username = UsernameAttributes{"cn"}

	tests := []subtest{
		{
			name:     "validpassword",
			username: "jane",
			password: "foo",
			want: connector.Identity{
				UserID:        "cn=jane,ou=People,ou=TestStartTLS,dc=example,dc=org",
				Username:      "jane",
				Email:         "janedoe@example.com",
				EmailVerified: true,
			},
		},
	}
	runTests(t, connectStartTLS, c, tests)
}

func TestInsecureSkipVerify(t *testing.T) {
	c := &Config{}
	c.UserSearch.BaseDN = "ou=People,ou=TestInsecureSkipVerify,dc=example,dc=org"
	c.UserSearch.NameAttr = "cn"
	c.UserSearch.EmailAttr = "mail"
	c.UserSearch.IDAttr = "DN"
	c.UserSearch.Username = UsernameAttributes{"cn"}

	tests := []subtest{
		{
			name:     "validpassword",
			username: "jane",
			password: "foo",
			want: connector.Identity{
				UserID:        "cn=jane,ou=People,ou=TestInsecureSkipVerify,dc=example,dc=org",
				Username:      "jane",
				Email:         "janedoe@example.com",
				EmailVerified: true,
			},
		},
	}
	runTests(t, connectInsecureSkipVerify, c, tests)
}

func TestLDAPS(t *testing.T) {
	c := &Config{}
	c.UserSearch.BaseDN = "ou=People,ou=TestLDAPS,dc=example,dc=org"
	c.UserSearch.NameAttr = "cn"
	c.UserSearch.EmailAttr = "mail"
	c.UserSearch.IDAttr = "DN"
	c.UserSearch.Username = UsernameAttributes{"cn"}

	tests := []subtest{
		{
			name:     "validpassword",
			username: "jane",
			password: "foo",
			want: connector.Identity{
				UserID:        "cn=jane,ou=People,ou=TestLDAPS,dc=example,dc=org",
				Username:      "jane",
				Email:         "janedoe@example.com",
				EmailVerified: true,
			},
		},
	}
	runTests(t, connectLDAPS, c, tests)
}

func TestLoginAfterFailover(t *testing.T) {
	c := &Config{}
	c.UserSearch.BaseDN = "ou=People,ou=TestLDAPS,dc=example,dc=org"
	c.UserSearch.NameAttr = "cn"
	c.UserSearch.EmailAttr = "mail"
	c.UserSearch.IDAttr = "DN"
	c.UserSearch.Username = UsernameAttributes{"cn"}

	tests := []subtest{
		{
			name:     "validpassword",
			username: "jane",
			password: "foo",
			want: connector.Identity{
				UserID:        "cn=jane,ou=People,ou=TestLDAPS,dc=example,dc=org",
				Username:      "jane",
				Email:         "janedoe@example.com",
				EmailVerified: true,
			},
		},
	}
	runTests(t, connectFailover, c, tests)
}

func TestUsernamePrompt(t *testing.T) {
	tests := map[string]struct {
		config   Config
		expected string
	}{
		"with usernamePrompt unset it returns \"\"": {
			config:   Config{},
			expected: "",
		},
		"with usernamePrompt set it returns that": {
			config:   Config{UsernamePrompt: "Email address"},
			expected: "Email address",
		},
	}

	for n, d := range tests {
		t.Run(n, func(t *testing.T) {
			conn := &ldapConnector{Config: d.config}
			if actual := conn.Prompt(); actual != d.expected {
				t.Errorf("expected %v, got %v", d.expected, actual)
			}
		})
	}
}

// fakeServer answers the first request of each connection, a bind or a StartTLS,
// with the LDAP result code.
type fakeServer struct {
	addr                 string
	code, requests, open atomic.Int32
}

const (
	noAnswer = -1
	// notice is a message that no request asked for, such as a notice of
	// disconnection.
	notice = -2
)

func serve(t *testing.T, code int32) *fakeServer {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	s := &fakeServer{addr: l.Addr().String()}
	s.code.Store(code)
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			s.open.Add(1)
			go func() {
				defer s.open.Add(-1)
				defer conn.Close()
				request := make([]byte, 1024)
				if n, _ := conn.Read(request); n == 0 {
					return
				}
				s.requests.Add(1)
				// The tag of a response is the one of the request plus one.
				id, tag, code := byte(1), request[5]+1, s.code.Load()
				if code == notice {
					id, code = 0, ldap.LDAPResultUnavailable
				}
				if code != noAnswer {
					conn.Write([]byte{0x30, 12, 2, 1, id, tag, 7, 10, 1, byte(code), 4, 0, 4, 0})
				}
				io.Copy(io.Discard, conn)
			}()
		}
	}()
	return s
}

func (s *fakeServer) wantRequests(t *testing.T, want int32) {
	t.Helper()
	if got := s.requests.Load(); got != want {
		t.Errorf("got %d requests, want %d", got, want)
	}
}

func TestHosts(t *testing.T) {
	open := func(t *testing.T, hosts ...string) *ldapConnector {
		c := &Config{Hosts: hosts, InsecureNoSSL: true, BindDN: "cn=admin", BindPW: "admin"}
		c.UserSearch.BaseDN = "ou=People,dc=example,dc=org"
		c.UserSearch.Username = UsernameAttributes{"uid"}
		conn, err := c.openConnector(slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		if limit := conn.connectTimeout > 0; limit != (len(hosts) > 1) {
			t.Fatalf("got limit %s for %d servers", conn.connectTimeout, len(hosts))
		}
		if len(hosts) > 1 {
			conn.connectTimeout = 100 * time.Millisecond
		}
		return conn
	}
	connect := func(c *ldapConnector) error {
		return c.do(t.Context(), func(*ldap.Conn) error { return nil })
	}
	aMinuteLater := func(s *server) {
		s.failedAt.Add(-int64(failoverRetryAfter))
	}

	for name, code := range map[string]int32{
		"no answer":   noAnswer,
		"unavailable": ldap.LDAPResultUnavailable,
	} {
		t.Run(name, func(t *testing.T) {
			first, second := serve(t, code), serve(t, ldap.LDAPResultSuccess)
			c := open(t, first.addr, second.addr)
			for range 2 {
				if err := connect(c); err != nil {
					t.Fatal(err)
				}
			}
			first.wantRequests(t, 1)
			second.wantRequests(t, 2)

			aMinuteLater(c.servers[0])
			var wg sync.WaitGroup
			for range 5 {
				wg.Go(func() {
					if err := connect(c); err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			first.wantRequests(t, 2)

			first.code.Store(ldap.LDAPResultSuccess)
			aMinuteLater(c.servers[0])
			for range 2 {
				if err := connect(c); err != nil {
					t.Fatal(err)
				}
			}
			first.wantRequests(t, 4)
		})
	}

	for name, code := range map[string]int32{
		"no TLS handshake":   ldap.LDAPResultSuccess,
		"notice in StartTLS": notice,
	} {
		t.Run(name, func(t *testing.T) {
			first, second := serve(t, code), serve(t, ldap.LDAPResultSuccess)
			c := open(t, first.addr, second.addr)
			c.InsecureNoSSL, c.StartTLS = false, true
			if err := connect(c); err == nil {
				t.Error("expected an error")
			}
			second.wantRequests(t, 1)
		})
	}

	t.Run("one server", func(t *testing.T) {
		first := serve(t, ldap.LDAPResultUnavailable)
		err := connect(open(t, first.addr))
		if want := `ldap: initial bind for user "cn=admin" failed: LDAP Result Code 52 "Unavailable": `; err == nil || err.Error() != want {
			t.Errorf("got error %v, want %s", err, want)
		}
		for deadline := time.Now().Add(5 * time.Second); first.open.Load() > 0; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the connection is still open")
			}
		}
	})

	t.Run("server names", func(t *testing.T) {
		c := open(t, "ldap1.example.com", "ldap2.example.com:1636")
		for i, want := range []string{"ldap1.example.com", "ldap2.example.com"} {
			if got := c.servers[i].tlsConfig.ServerName; got != want {
				t.Errorf("got server name %q, want %q", got, want)
			}
		}
	})

	t.Run("slow login", func(t *testing.T) {
		first := serve(t, ldap.LDAPResultSuccess)
		c := open(t, first.addr, first.addr)
		err := c.do(t.Context(), func(conn *ldap.Conn) error {
			failed := make(chan error, 1)
			go func() { failed <- conn.Bind("cn=jane", "foo") }()
			select {
			case err := <-failed:
				return err
			case <-time.After(2 * c.connectTimeout):
				return nil
			}
		})
		if err != nil {
			t.Error(err)
		}
	})

	t.Run("wrong bindPW", func(t *testing.T) {
		first, second := serve(t, ldap.LDAPResultInvalidCredentials), serve(t, ldap.LDAPResultSuccess)
		c := open(t, first.addr, second.addr)
		for range 2 {
			if err := connect(c); !ldap.IsErrorWithCode(err, ldap.LDAPResultInvalidCredentials) {
				t.Errorf("got error %v, want invalid credentials", err)
			}
		}
		second.wantRequests(t, 0)
	})

	t.Run("all fail", func(t *testing.T) {
		first, second := serve(t, ldap.LDAPResultBusy), serve(t, ldap.LDAPResultUnavailable)
		c := open(t, first.addr, second.addr)
		for range 2 {
			err := connect(c)
			if err == nil || !strings.Contains(err.Error(), first.addr) || !strings.Contains(err.Error(), second.addr) {
				t.Errorf("got error %v, want one with %s and %s", err, first.addr, second.addr)
			}
		}
		second.wantRequests(t, 2)
	})

	for name, c := range map[string]Config{
		"host and hosts": {Host: "a.example.com", Hosts: []string{"b.example.com"}},
		"empty host":     {Hosts: []string{"a.example.com", ""}},
		"no host":        {},
	} {
		t.Run(name, func(t *testing.T) {
			c.UserSearch.BaseDN = "ou=People,dc=example,dc=org"
			c.UserSearch.Username = UsernameAttributes{"uid"}
			if _, err := c.openConnector(slog.New(slog.DiscardHandler)); err == nil {
				t.Error("expected an error")
			}
		})
	}
}

func TestDefaultPort(t *testing.T) {
	tests := []struct {
		name string
		conf Config
		want string
	}{
		{name: "ldaps", want: "ldap.example.com:636"},
		{name: "insecure", conf: Config{InsecureNoSSL: true}, want: "ldap.example.com:389"},
		{name: "starttls", conf: Config{StartTLS: true}, want: "ldap.example.com:389"},
		{name: "empty port", conf: Config{Host: "ldap.example.com:"}, want: "ldap.example.com:636"},
		{name: "ipv6", conf: Config{Host: "2001:db8::"}, want: "[2001:db8::]:636"},
		{name: "ipv6 in brackets", conf: Config{Host: "[::1]"}, want: "[::1]:636"},
		{name: "explicit port", conf: Config{Host: "ldap.example.com:1389", StartTLS: true}, want: "ldap.example.com:1389"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := tt.conf
			if c.Host == "" {
				c.Host = "ldap.example.com"
			}
			c.UserSearch.BaseDN = "ou=People,dc=example,dc=org"
			c.UserSearch.Username = UsernameAttributes{"uid"}

			conn, err := c.openConnector(slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatal(err)
			}
			if got := conn.servers[0].addr; got != tt.want {
				t.Errorf("got host %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGetAttrsIgnoresNameCase(t *testing.T) {
	c := &ldapConnector{logger: slog.New(slog.DiscardHandler)}
	entry := *ldap.NewEntry("cn=jane,dc=example,dc=org", map[string][]string{
		"sAMAccountName": {"jane"},
	})

	for name, want := range map[string]string{
		"sAMAccountName": "jane",
		"samaccountname": "jane",
		"dn":             "cn=jane,dc=example,dc=org",
		"DN":             "cn=jane,dc=example,dc=org",
		"mail":           "",
	} {
		if got := c.getAttr(entry, name); got != want {
			t.Errorf("getAttr(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestUsernameAttributesUnmarshal(t *testing.T) {
	tests := []struct {
		name    string
		json    string
		want    UsernameAttributes
		wantErr bool
	}{
		{name: "single string", json: `"uid"`, want: UsernameAttributes{"uid"}},
		{name: "array of strings", json: `["uid","mail"]`, want: UsernameAttributes{"uid", "mail"}},
		{name: "single element array", json: `["cn"]`, want: UsernameAttributes{"cn"}},
		{name: "empty string", json: `""`, want: nil},
		{name: "invalid type", json: `123`, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got UsernameAttributes
			err := got.UnmarshalJSON([]byte(tt.json))
			if (err != nil) != tt.wantErr {
				t.Fatalf("UnmarshalJSON() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr {
				if diff := pretty.Compare(tt.want, got); diff != "" {
					t.Errorf("unexpected result: %s", diff)
				}
			}
		})
	}
}

func TestNestedGroups(t *testing.T) {
	c := &Config{}
	c.UserSearch.BaseDN = "ou=People,ou=TestNestedGroups,dc=example,dc=org"
	c.UserSearch.NameAttr = "cn"
	c.UserSearch.EmailAttr = "mail"
	c.UserSearch.IDAttr = "DN"
	c.UserSearch.Username = UsernameAttributes{"cn"}

	c.GroupSearch.BaseDN = "ou=TestNestedGroups,dc=example,dc=org"
	c.GroupSearch.UserMatchers = []UserMatcher{
		{
			UserAttr:  "DN",
			GroupAttr: "member",
			// Enable Recursive Search
			RecursionGroupAttr: "member",
		},
	}
	c.GroupSearch.NameAttr = "cn"

	tests := []subtest{
		{
			name:     "nestedgroups_jane",
			username: "jane",
			password: "foo",
			groups:   true,
			want: connector.Identity{
				UserID:        "cn=jane,ou=People,ou=TestNestedGroups,dc=example,dc=org",
				Username:      "jane",
				Email:         "janedoe@example.com",
				EmailVerified: true,
				Groups:        []string{"childGroup", "circularGroup1", "intermediateGroup", "circularGroup2", "parentGroup"},
			},
		},
		{
			name:     "nestedgroups_john",
			username: "john",
			password: "bar",
			groups:   true,
			want: connector.Identity{
				UserID:        "cn=john,ou=People,ou=TestNestedGroups,dc=example,dc=org",
				Username:      "john",
				Email:         "johndoe@example.com",
				EmailVerified: true,
				Groups:        []string{"circularGroup2", "intermediateGroup", "circularGroup1", "parentGroup"},
			},
		},
	}
	runTests(t, connectLDAP, c, tests)
}

func TestGroupsWithoutMatchingAttributes(t *testing.T) {
	c := &ldapConnector{logger: slog.New(slog.DiscardHandler)}
	c.GroupSearch.BaseDN = "ou=Groups,dc=example,dc=org"
	c.GroupSearch.UserMatchers = []UserMatcher{{UserAttr: "uid", GroupAttr: "memberUid"}}
	groups, err := c.groups(t.Context(), ldap.Entry{DN: "cn=jane,dc=example,dc=org"})
	if err != nil || len(groups) != 0 {
		t.Fatalf("expected no groups without contacting LDAP, got %v, %v", groups, err)
	}
}

func TestNestedGroupsWithMultipleMatchers(t *testing.T) {
	ldapHost := os.Getenv("DEX_LDAP_HOST")
	if ldapHost == "" {
		t.Skipf(`test environment variable "DEX_LDAP_HOST" not set, skipping`)
	}

	c := &Config{Host: fmt.Sprintf("%s:%s", ldapHost, getenv("DEX_LDAP_PORT", "389")), InsecureNoSSL: true}
	c.BindDN = "cn=admin,dc=example,dc=org"
	c.BindPW = "admin"
	c.UserSearch.BaseDN = "ou=People,ou=TestNestedGroupMatchers,dc=example,dc=org"
	c.UserSearch.NameAttr = "cn"
	c.UserSearch.EmailAttr = "mail"
	c.UserSearch.IDAttr = "DN"
	c.UserSearch.Username = UsernameAttributes{"cn"}
	c.GroupSearch.BaseDN = "ou=Groups,ou=TestNestedGroupMatchers,dc=example,dc=org"
	c.GroupSearch.NameAttr = "description"
	conn, err := c.openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	userDN := "cn=jane," + c.UserSearch.BaseDN
	// LDAP does not guarantee search order. Preserve the order of each search
	// rather than assuming an order for the entries in the fixture.
	names := func(attr string) []string {
		var entries []*ldap.Entry
		err := conn.do(t.Context(), func(client *ldap.Conn) error {
			var err error
			entries, _, err = conn.queryGroups(client, attr, userDN)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, conn.getAttr(*entry, c.GroupSearch.NameAttr))
		}
		return names
	}
	directNames := names("member")
	recursiveNames := names("owner")
	var unseenRecursiveNames []string
	for _, name := range recursiveNames {
		if name != "Shared" {
			unseenRecursiveNames = append(unseenRecursiveNames, name)
		}
	}

	direct := UserMatcher{UserAttr: "DN", GroupAttr: "member"}
	recursive := UserMatcher{UserAttr: "DN", GroupAttr: "owner", RecursionGroupAttr: "member"}
	otherRecursive := UserMatcher{UserAttr: "DN", GroupAttr: "seeAlso", RecursionGroupAttr: "member"}
	for _, test := range []struct {
		name     string
		matchers []UserMatcher
		want     []string
		nameAttr string
		wantErr  bool
	}{
		{
			name:     "nonrecursive duplicates are retained",
			matchers: []UserMatcher{direct, direct},
			want:     slices.Concat(directNames, directNames),
		},
		{
			name:     "recursive matcher sees earlier nonrecursive names",
			matchers: []UserMatcher{direct, recursive},
			want:     slices.Concat(directNames, unseenRecursiveNames, []string{"parent"}),
		},
		{
			name:     "recursive matchers share seen names",
			matchers: []UserMatcher{recursive, otherRecursive},
			want:     slices.Concat(recursiveNames, []string{"parent", "directOnly", "extraParent"}),
		},
		{
			name:     "nonrecursive matcher updates names seen by later recursion",
			matchers: []UserMatcher{recursive, direct, otherRecursive},
			want:     slices.Concat(recursiveNames, []string{"parent"}, directNames),
		},
		{
			name:     "missing nonrecursive group name",
			matchers: []UserMatcher{direct},
			nameAttr: "businessCategory",
			wantErr:  true,
		},
		{
			name:     "missing recursive group name",
			matchers: []UserMatcher{recursive},
			nameAttr: "businessCategory",
			wantErr:  true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			c.GroupSearch.UserMatchers = test.matchers
			c.GroupSearch.NameAttr = test.nameAttr
			if c.GroupSearch.NameAttr == "" {
				c.GroupSearch.NameAttr = "description"
			}
			runTests(t, connectLDAP, c, []subtest{{
				name: "login and refresh", username: "jane", password: "foo", groups: true,
				wantErr: test.wantErr,
				want: connector.Identity{
					UserID:        userDN,
					Username:      "jane",
					Email:         "janedoe@example.com",
					EmailVerified: true,
					Groups:        test.want,
				},
			}})
		})
	}
}

func getenv(key, defaultVal string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return defaultVal
}

// runTests runs a set of tests against an LDAP schema.
//
// The tests require LDAP to be running.
// You can use the provided docker-compose file to setup an LDAP server.
func runTests(t *testing.T, connMethod connectionMethod, config *Config, tests []subtest) {
	ldapHost := os.Getenv("DEX_LDAP_HOST")
	if ldapHost == "" {
		t.Skipf(`test environment variable "DEX_LDAP_HOST" not set, skipping`)
	}

	// Shallow copy.
	c := *config

	// We need to configure host parameters but don't want to overwrite user or
	// group search configuration.
	switch connMethod {
	case connectStartTLS:
		c.Host = fmt.Sprintf("%s:%s", ldapHost, getenv("DEX_LDAP_PORT", "389"))
		c.RootCA = "testdata/certs/ca.crt"
		c.StartTLS = true
	case connectLDAPS:
		c.Host = fmt.Sprintf("%s:%s", ldapHost, getenv("DEX_LDAP_TLS_PORT", "636"))
		c.RootCA = "testdata/certs/ca.crt"
	case connectInsecureSkipVerify:
		c.Host = fmt.Sprintf("%s:%s", ldapHost, getenv("DEX_LDAP_TLS_PORT", "636"))
		c.InsecureSkipVerify = true
	case connectLDAP:
		c.Host = fmt.Sprintf("%s:%s", ldapHost, getenv("DEX_LDAP_PORT", "389"))
		c.InsecureNoSSL = true
	case connectFailover:
		c.Hosts = []string{"127.0.0.1:1", fmt.Sprintf("%s:%s", ldapHost, getenv("DEX_LDAP_TLS_PORT", "636"))}
		c.RootCA = "testdata/certs/ca.crt"
	}

	c.BindDN = "cn=admin,dc=example,dc=org"
	c.BindPW = "admin"

	l := slog.New(slog.DiscardHandler)

	conn, err := c.openConnector(l)
	if err != nil {
		t.Errorf("open connector: %v", err)
	}

	for _, test := range tests {
		if test.name == "" {
			t.Fatal("go a subtest with no name")
		}

		// Run the subtest.
		t.Run(test.name, func(t *testing.T) {
			s := connector.Scopes{OfflineAccess: true, Groups: test.groups}
			ident, validPW, err := conn.Login(context.Background(), s, test.username, test.password)
			if err != nil {
				if !test.wantErr {
					t.Fatalf("query failed: %v", err)
				}
				return
			}
			if test.wantErr {
				t.Fatalf("wanted query to fail")
			}

			if !validPW {
				if !test.wantBadPW {
					t.Fatalf("invalid password: %v", err)
				}
				return
			}

			if test.wantBadPW {
				t.Fatalf("wanted invalid password")
			}
			got := ident
			got.ConnectorData = nil

			if diff := pretty.Compare(test.want, got); diff != "" {
				t.Error(diff)
				return
			}

			// Verify that refresh tokens work.
			ident, err = conn.Refresh(context.Background(), s, ident)
			if err != nil {
				t.Errorf("refresh failed: %v", err)
			}

			got = ident
			got.ConnectorData = nil

			if diff := pretty.Compare(test.want, got); diff != "" {
				t.Errorf("after refresh: %s", diff)
			}
		})
	}
}
