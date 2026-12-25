package connector

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

func TestCheckRefreshable(t *testing.T) {
	past, future := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	tests := []struct {
		name  string
		token oauth2.Token
		want  error
	}{
		{"valid access token", oauth2.Token{AccessToken: "a", Expiry: future}, nil},
		{"access token that never expires", oauth2.Token{AccessToken: "a"}, nil},
		{"expired with a refresh token", oauth2.Token{AccessToken: "a", RefreshToken: "r", Expiry: past}, nil},
		{"expired without a refresh token", oauth2.Token{AccessToken: "a", Expiry: past}, ErrNoRefreshToken},
		{"empty", oauth2.Token{}, ErrNoRefreshToken},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorIs(t, CheckRefreshable(&tc.token), tc.want)
		})
	}
}

func TestCallbackError(t *testing.T) {
	tests := []struct {
		name string
		code string
		want func(t *testing.T, err error)
	}{
		{
			name: "access_denied",
			code: "access_denied",
			want: func(t *testing.T, err error) {
				var deniedErr *AccessDeniedError
				require.ErrorAs(t, err, &deniedErr)
				require.Equal(t, "the user denied the request", deniedErr.Description)
			},
		},
		{
			name: "server_error",
			code: "server_error",
			want: func(t *testing.T, err error) {
				var unavailableErr *UpstreamUnavailableError
				require.ErrorAs(t, err, &unavailableErr)
			},
		},
		{
			name: "temporarily_unavailable",
			code: "temporarily_unavailable",
			want: func(t *testing.T, err error) {
				var unavailableErr *UpstreamUnavailableError
				require.ErrorAs(t, err, &unavailableErr)
			},
		},
		{
			name: "other code stays an OAuth2Error",
			code: "invalid_request",
			want: func(t *testing.T, err error) {
				var oauth2Err *OAuth2Error
				require.ErrorAs(t, err, &oauth2Err)
				require.Equal(t, "invalid_request", oauth2Err.Code)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.want(t, CallbackError(tc.code, "the user denied the request"))
		})
	}
}

func TestExchangeError(t *testing.T) {
	retrieveErr := func(status int, code string) *oauth2.RetrieveError {
		return &oauth2.RetrieveError{
			Response:  &http.Response{StatusCode: status},
			ErrorCode: code,
		}
	}

	tests := []struct {
		name string
		err  error
		want func(t *testing.T, err error)
	}{
		{
			name: "invalid_grant is a rejected code",
			err:  retrieveErr(http.StatusBadRequest, "invalid_grant"),
			want: func(t *testing.T, err error) {
				var grantErr *InvalidGrantError
				require.ErrorAs(t, err, &grantErr)
				var re *oauth2.RetrieveError
				require.ErrorAs(t, err, &re, "the upstream error stays in the chain")
			},
		},
		{
			name: "bad_verification_code is a rejected code",
			err:  retrieveErr(http.StatusBadRequest, "bad_verification_code"),
			want: func(t *testing.T, err error) {
				var grantErr *InvalidGrantError
				require.ErrorAs(t, err, &grantErr)
			},
		},
		{
			name: "wrapped invalid_grant is still classified",
			err:  fmt.Errorf("verify: %w", retrieveErr(http.StatusBadRequest, "invalid_grant")),
			want: func(t *testing.T, err error) {
				var grantErr *InvalidGrantError
				require.ErrorAs(t, err, &grantErr)
			},
		},
		{
			name: "server_error code is upstream",
			err:  retrieveErr(http.StatusBadRequest, "server_error"),
			want: func(t *testing.T, err error) {
				var unavailableErr *UpstreamUnavailableError
				require.ErrorAs(t, err, &unavailableErr)
			},
		},
		{
			name: "5xx answer is upstream",
			err:  retrieveErr(http.StatusBadGateway, ""),
			want: func(t *testing.T, err error) {
				var unavailableErr *UpstreamUnavailableError
				require.ErrorAs(t, err, &unavailableErr)
			},
		},
		{
			name: "other 4xx is a server fault",
			err:  retrieveErr(http.StatusUnauthorized, "invalid_client"),
			want: func(t *testing.T, err error) {
				var grantErr *InvalidGrantError
				var unavailableErr *UpstreamUnavailableError
				require.False(t, errors.As(err, &grantErr))
				require.False(t, errors.As(err, &unavailableErr))
			},
		},
		{
			name: "unreachable endpoint is upstream",
			err: &url.Error{
				Op:  "Post",
				URL: "https://idp.example.com/token",
				Err: errors.New("connect: connection refused"),
			},
			want: func(t *testing.T, err error) {
				var unavailableErr *UpstreamUnavailableError
				require.ErrorAs(t, err, &unavailableErr)
			},
		},
		{
			name: "canceled request is not upstream",
			err:  &url.Error{Op: "Post", URL: "https://idp.example.com/token", Err: context.Canceled},
			want: func(t *testing.T, err error) {
				var unavailableErr *UpstreamUnavailableError
				require.False(t, errors.As(err, &unavailableErr))
			},
		},
		{
			name: "client timeout is upstream",
			err:  &url.Error{Op: "Post", URL: "https://idp.example.com/token", Err: context.DeadlineExceeded},
			want: func(t *testing.T, err error) {
				var unavailableErr *UpstreamUnavailableError
				require.ErrorAs(t, err, &unavailableErr)
			},
		},
		{
			name: "unclassified error stays a server fault",
			err:  errors.New("oauth2: server response missing access_token"),
			want: func(t *testing.T, err error) {
				var grantErr *InvalidGrantError
				var unavailableErr *UpstreamUnavailableError
				require.False(t, errors.As(err, &grantErr))
				require.False(t, errors.As(err, &unavailableErr))
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ExchangeError("github", tc.err)
			require.Error(t, err)
			require.Contains(t, err.Error(), "github: failed to get token", "the connector prefix is kept")
			tc.want(t, err)
		})
	}
}

func TestExchangeErrorClientTimeoutIsUpstream(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer server.Close()
	defer close(release)

	client := &http.Client{Timeout: 50 * time.Millisecond}
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, client)
	config := &oauth2.Config{
		ClientID:     "client-id",
		ClientSecret: "client-secret",
		Endpoint:     oauth2.Endpoint{TokenURL: server.URL},
	}

	_, err := config.Exchange(ctx, "test-code")
	require.Error(t, err)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	classified := ExchangeError("oidc", err)
	var unavailableErr *UpstreamUnavailableError
	require.ErrorAs(t, classified, &unavailableErr)
}
