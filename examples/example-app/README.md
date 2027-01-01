# Example app

The example app is a workbench for trying out dex and showing what it can do.
It runs the flows dex implements, shows what is sent and what comes back, and
drives dex's gRPC API. It is not a minimal reference client, so look elsewhere
for the shortest way to add OpenID Connect to an application.

## Running it

Run both commands from the repository root, each in its own terminal.

```
go run ./cmd/dex serve examples/config-dev.yaml
```

```
cd examples && go run ./example-app
```

Open `http://127.0.0.1:5555`. The app expects dex at
`http://127.0.0.1:5556/dex`. The example config has a mock connector and one
local user, `admin@example.com` with the password `password`.

The example config leaves [sessions](#sessions) off. To try everything, make
these changes in a copy of `examples/config-dev.yaml`:

```yaml
oauth2:
  # Add to the existing oauth2 block. Enables the implicit and hybrid flows.
  responseTypes: ["code", "token", "id_token"]
  # Enables ID-JAG.
  tokenExchange:
    tokenTypes:
      - urn:ietf:params:oauth:token-type:id-jag

sessions:
  cookieName: dex_session

staticClients:
  - id: example-app
    # Keep the existing settings and add the policy for ID-JAG.
    idJAGPolicies:
      audiences:
        "https://chat.example/":
          scopes: ["chat.read"]
```

Then start dex with the feature flags for sessions and the admin API, and the
app with the address of the gRPC API:

```
DEX_SESSIONS_ENABLED=true \
DEX_API_SESSIONS_IDENTITIES_CRUD=true \
DEX_API_CONNECTORS_CRUD=true \
  go run ./cmd/dex serve my-config.yaml
```

```
cd examples && go run ./example-app --grpc-addr 127.0.0.1:5557
```

## Two modes

The toggle at the top of the sidebar switches between them, and the sidebar
lists the pages of the current one. On a narrow screen it becomes a top bar.

The Flow tester mode is an OpenID Connect client. The Admin API mode is a
console for dex's gRPC API. They share a process and nothing else: tokens from
the Flow tester do not authenticate anything in the Admin API.

## Flow tester

Each flow and tool is its own page. The sidebar lists browser flows, direct
grants, then tokens and tools. Every page starts with a card that says who is
signed in to the app.

### Browser flows

Authorization code and device code go through dex's pages in the browser. They
are the only flows that sign the browser in to the app. Running a direct grant
or a tool leaves the signed-in user as it was.

The token page shows the tokens, the claims, the authorization request, the
token request with its secrets hidden or shortened, and the response of the
token endpoint. For an implicit or hybrid response it also shows what arrived in
the URL fragment.

The front page is the authorization code flow. The device flow has its own page,
Device code, which takes scopes and cross-client audiences and nothing else. It
is listed only when dex advertises the device grant.

### Authorization request options

The options on the front page apply to Run authorization code, whatever response
type is picked.

| Option | What it does | What dex needs |
|---|---|---|
| Scopes | Adds scopes, including ones you type in. | `offline_access` returns a refresh token if the connector supports it. |
| No scope parameter | Leaves `scope` out. dex adds a client's `defaultScopes` to every request, so this asks for exactly those. | `defaultScopes` on the client, including `openid`. |
| `audience` | Asks for a token another client accepts, as the scope `audience:server:client_id:<id>`. | That client lists `example-app` in `trustedPeers`. |
| `connector_id` | Skips the connector list. | A connector with that ID. |
| `response_type` | Code, implicit or hybrid flow. | `oauth2.responseTypes` for anything but `code`. |
| `code_challenge_method` | PKCE: `S256`, `plain` or off. | `plain` is offered only if dex advertises it. |
| `prompt` | `none`, `login`, `consent` or `select_account`. | `none` needs sessions. |
| `max_age` | How old the sign-in at dex may be, in seconds. | Sessions. |
| `login_hint` | Prefills the username on the password form. | The local connector or another one that uses the hint. |
| `id_token_hint` | Sends the token in the box. It is prefilled with the app's ID token when you are signed in; paste another one to test, or clear it to send none. | Sessions. |

With sessions on, `prompt=login` and `max_age` send you back to the connector of
the current session. The mock connector signs you in without showing a page, so
use the local connector to see a password form.

### Direct grants

These call the token endpoint from a form. The sidebar lists a grant only when
dex advertises it in discovery.

- Client credentials needs `client_credentials` in `oauth2.grantTypes`.
- Refresh token needs `refresh_token`, which is on by default.
- Token exchange needs `urn:ietf:params:oauth:grant-type:token-exchange` and a
  connector that can verify the token you bring. The mock connector accepts any
  string.
- Password needs `password` and `oauth2.passwordConnector`. It is deprecated.

### ID-JAG

An Identity Assertion JWT Authorization Grant (ID-JAG) is a short-lived JWT
naming the user, addressed to another authorization server. dex issues one
through token exchange. The subject token must be an ID token dex issued to this
client, and dex requires `connector_id` for a token exchange: the connector is
what verifies the subject token. The sidebar lists it when discovery advertises it, which
takes `oauth2.tokenExchange.tokenTypes`, and dex grants it only under an
`idJAGPolicies` entry of the client. The form is filled with your ID token once
you are signed in. The result page shows the header and claims of the grant.

### Tools

- Introspection asks dex whether it still honours a token.
- Local verification checks the signature and lifetime against dex's keys, as a
  resource server would. A revoked token passes verification and fails
  introspection.
- UserInfo fetches claims with an access token.
- Keys lists the signing keys and says which one signed a JWT.
- Discovery prints the metadata document and summarizes what is enabled. The app
  itself keeps what it read at startup.
- Refresh redeems a refresh token.

A request that fails shows the error and the provider's answer, with a link back
to the form filled in as you sent it, except for passwords and secrets. The
Tokens page shows the last result, which need not be the app's own sign-in.

After a successful run the front page keeps the options you sent until you sign
out or choose Reset to defaults. The `id_token_hint` box shows the token held
now, or stays empty if you cleared it.

## Sessions

The app keeps its own session for each browser. Three mechanisms keep it in step
with dex.

### Refresh

When the front page loads and the token has expired, the app redeems the refresh
token. If dex refuses, the app signs the browser out. How long a token lasts is
set by `expiry.idTokens` in dex.

### Session check

The app redirects to dex with `prompt=none` to ask whether dex still has a
session. It does so only when discovery advertises `end_session_endpoint`, which
dex does when sessions are enabled: a `sessions` block in the config and
`DEX_SESSIONS_ENABLED=true`. The check happens only on the front page:

- For a signed-in browser, on every load, unless a check ran less than 2s ago.
- For a browser that is not signed in, on its first load, and then no more often
  than `--session-check-interval` (30s by default). This is how the app picks up
  a session you already have with dex.

A signed-in browser is signed out when dex answers `login_required`. Other errors,
such as `consent_required`, leave the sign-in in place. The front page says why
the last sign-in ended.

`--session-check-interval=0` turns the check off for both.

Without sessions there is no check, whatever the flag says. The app's sign-in
then lasts until its tokens can no longer be refreshed, and the card says so.

### Back-channel logout

When a session ends at dex, dex posts a logout token to the app. A Flow tester
page learns of it over server-sent events and shows a notice without a reload.
Only the visible tab holds the stream, and a hidden one hears when it is shown.
This needs sessions, and `backchannelLogoutURI` on the client:

```yaml
backchannelLogoutURI: http://127.0.0.1:5555/backchannel-logout
```

The example config already sets it, along with `postLogoutRedirectURIs` for the
log out button.

## Public client

Run the app with an empty secret to act as a public client:

```
cd examples && go run ./example-app --client-secret=""
```

In dex, set `public: true` on the client and remove its `secret`. A public client
cannot have `idJAGPolicies`, so remove those too.

The app then sends no secret anywhere and always uses PKCE with `S256` in the
authorization code flow. Client credentials and ID-JAG need a secret, and the
sidebar says they are unavailable.

## Admin API

The console talks to the address in `--grpc-addr`. Without the flag the page says
how to connect it.

| Section | What you can do | Feature flag |
|---|---|---|
| Clients | List, create, edit and delete clients, including their default scopes. | |
| Passwords | Manage local users and verify a password. | |
| Connectors | List connectors, and create, edit and delete those kept in storage. | `DEX_API_CONNECTORS_CRUD` |
| Users | See identities, consents and MFA devices. Lock, unlock and delete. | `DEX_API_SESSIONS_IDENTITIES_CRUD` |
| Sessions | See and end sessions, all or one user's, and that user's refresh tokens. | `DEX_API_SESSIONS_IDENTITIES_CRUD` |
| Discovery | Read dex's metadata over gRPC. | |

The API's `UpdateClient` carries no secret and no public flag. To change either,
delete the client and create it again. `UpdatePassword` finds an entry by email
and changes the username and the password only.

Revoke a user's refresh token in Sessions, then let the app refresh: the sign-in
ends.

A client's refresh token lifetime is `standalone`, where refresh tokens outlive
the browser session, or `session`, where they stop refreshing when it ends.

A locked account is refused new logins, token exchange and refresh. Its sessions
carry on until you terminate them.

### Ending a session from the console

This uses both modes and needs sessions and back-channel logout.

1. Sign in on the Flow tester front page and leave the tab open.
2. In a second tab, open Admin API, then Users, and pick the user you signed in
   as. At the top of the user page, choose Sessions.
3. Terminate all sessions.

The first tab shows that it was signed out by back-channel logout.

### TLS

The connection is plaintext unless you pass `--grpc-ca`. The client certificate
and key are used only together with it. `examples/grpc-client/cert-gen` makes a
set of certificates in the directory you run it from. With dex's `grpc` block set
to use them:

```
--grpc-addr 127.0.0.1:5557 \
--grpc-ca ca.crt \
--grpc-client-cert client.crt \
--grpc-client-key client.key
```

The paths are relative to the directory the app runs in.

## Security

The admin console has no authentication of its own. Anyone who can reach the
app can manage dex through it, including reading client secrets. It relies on
listening on a loopback address, which is the default, so do not point
`--listen` at an address others can reach. The app refuses cross-origin requests
that change something, so another web page cannot submit its forms. It also
answers only requests whose `Host` is the host of `--listen` or `--redirect-uri`,
or a loopback name when it listens on loopback, which stops DNS rebinding. Other
requests get `421 Misdirected Request`, so to reach the app under another name,
give that name in `--redirect-uri`.

## Flags

| Flag | Default | Meaning |
|---|---|---|
| `--issuer` | `http://127.0.0.1:5556/dex` | URL of dex. |
| `--issuer-root-ca` | host certificates | Root CA file for the issuer. |
| `--client-id` | `example-app` | Client ID. |
| `--client-secret` | `ZXhhbXBsZS1hcHAtc2VjcmV0` | Client secret. Empty means public client. |
| `--redirect-uri` | `http://127.0.0.1:5555/callback` | Callback URL. Its path is where the app serves the callback. |
| `--pkce` | `true` | Default PKCE option: `S256`, or off when `false`. |
| `--session-check-interval` | `30s` | Paces the session check for a browser that is not signed in. `0` turns the check off. Unused when dex has no sessions. |
| `--grpc-addr` | none | Address of dex's gRPC API. |
| `--grpc-ca` | none | CA certificate for the gRPC API. |
| `--grpc-client-cert` | none | Client certificate for the gRPC API. |
| `--grpc-client-key` | none | Client key for the gRPC API. |
| `--listen` | `http://127.0.0.1:5555` | Address the app listens at. |
| `--tls-cert` | none | Certificate for serving HTTPS. |
| `--tls-key` | none | Key for serving HTTPS. |
| `--debug` | `false` | Print requests to and responses from the issuer. |
