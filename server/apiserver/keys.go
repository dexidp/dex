package apiserver

import (
	"context"
	"errors"
	"fmt"

	"github.com/dexidp/dex/api/v2"
	"github.com/dexidp/dex/server/signer"
)

func (d dexAPI) RotateKeys(ctx context.Context, req *api.RotateKeysReq) (*api.RotateKeysResp, error) {
	rotator, ok := d.signer.(signer.Rotator)
	if !ok {
		return nil, errors.New("the configured signer does not support key rotation through the API: with the Vault signer, rotate the key in Vault")
	}

	if err := rotator.RotateKeys(ctx, req.RevokeOldKeys); err != nil {
		d.logger.Error("api: failed to rotate signing keys", "revoke_old_keys", req.RevokeOldKeys, "err", err)
		return nil, fmt.Errorf("rotate keys: %v", err)
	}

	d.logger.Info("api: rotated signing keys", "revoke_old_keys", req.RevokeOldKeys)
	return &api.RotateKeysResp{}, nil
}
