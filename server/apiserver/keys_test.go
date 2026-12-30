package apiserver

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/api/v2"
	"github.com/dexidp/dex/server/signer"
	"github.com/dexidp/dex/storage/memory"
)

func TestRotateKeys(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		name := "keep old keys"
		if revoke {
			name = "revoke old keys"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			logger := newLogger(t)
			s := memory.New(logger)

			cfg := signer.LocalConfig{KeysRotationPeriod: "6h"}
			sig, err := cfg.Open(ctx, s, time.Hour, time.Now, logger)
			require.NoError(t, err)
			sig.Start(ctx)

			token, err := sig.Sign(ctx, []byte(`{"sub":"foo"}`))
			require.NoError(t, err)
			before, err := s.GetKeys(ctx)
			require.NoError(t, err)

			d := NewAPI(s, logger, "test", nil, nil, nil, nil, sig)
			_, err = d.RotateKeys(ctx, &api.RotateKeysReq{RevokeOldKeys: revoke})
			require.NoError(t, err)

			after, err := s.GetKeys(ctx)
			require.NoError(t, err)
			require.NotEqual(t, before.SigningKey.KeyID, after.SigningKey.KeyID)

			_, err = (&signer.KeySet{Signer: sig}).VerifySignature(ctx, token)
			if revoke {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestRotateKeysVault(t *testing.T) {
	logger := newLogger(t)

	sig, err := (&signer.VaultConfig{Addr: "http://127.0.0.1:0", KeyName: "dex"}).Open(t.Context())
	require.NoError(t, err)

	d := NewAPI(memory.New(logger), logger, "test", nil, nil, nil, nil, sig)
	_, err = d.RotateKeys(t.Context(), &api.RotateKeysReq{})
	require.ErrorContains(t, err, "rotate the key in Vault")
}
