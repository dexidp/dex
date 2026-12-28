package storage

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type statusError int

func (e statusError) Error() string   { return http.StatusText(int(e)) }
func (e statusError) StatusCode() int { return int(e) }

// healthStorage answers the requests of the health check with createErr and
// deleteErr.
type healthStorage struct {
	Storage

	createErr error
	deleteErr error
}

func (s *healthStorage) CreateAuthRequest(context.Context, AuthRequest) error {
	return s.createErr
}

func (s *healthStorage) DeleteAuthRequest(context.Context, string) error {
	return s.deleteErr
}

func TestCustomHealthCheckFunc(t *testing.T) {
	tests := []struct {
		name        string
		storage     *healthStorage
		wantErr     bool
		wantDetails bool
	}{
		{
			name:    "storage works",
			storage: &healthStorage{},
		},
		{
			name:        "create is throttled",
			storage:     &healthStorage{createErr: statusError(http.StatusTooManyRequests)},
			wantDetails: true,
		},
		{
			name:        "delete is throttled",
			storage:     &healthStorage{deleteErr: statusError(http.StatusTooManyRequests)},
			wantDetails: true,
		},
		{
			name:    "server error",
			storage: &healthStorage{createErr: statusError(http.StatusInternalServerError)},
			wantErr: true,
		},
		{
			name:    "forbidden",
			storage: &healthStorage{createErr: statusError(http.StatusForbidden)},
			wantErr: true,
		},
		{
			name:    "delete fails",
			storage: &healthStorage{deleteErr: statusError(http.StatusServiceUnavailable)},
			wantErr: true,
		},
		{
			name:    "storage is unreachable",
			storage: &healthStorage{createErr: errors.New("dial tcp 127.0.0.1:443: connect: connection refused")},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			check := NewCustomHealthCheckFunc(tt.storage, time.Now)
			details, err := check(t.Context())
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantDetails, details != nil, "details: %v", details)
		})
	}
}
