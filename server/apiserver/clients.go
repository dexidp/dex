package apiserver

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dexidp/dex/api/v2"
	"github.com/dexidp/dex/storage"
)

func (d dexAPI) GetClient(ctx context.Context, req *api.GetClientReq) (*api.GetClientResp, error) {
	c, err := d.s.GetClient(ctx, req.Id)
	if err != nil {
		return nil, err
	}

	return &api.GetClientResp{
		Client: &api.Client{
			Id:                     c.ID,
			Name:                   c.Name,
			Secret:                 c.Secret,
			RedirectUris:           c.RedirectURIs,
			TrustedPeers:           c.TrustedPeers,
			Public:                 c.Public,
			LogoUrl:                c.LogoURL,
			AllowedConnectors:      c.AllowedConnectors,
			GrantTypes:             c.GrantTypes,
			SsoSharedWith:          c.SSOSharedWith,
			BackchannelLogoutUri:   c.BackchannelLogoutURI,
			PostLogoutRedirectUris: c.PostLogoutRedirectURIs,
			RefreshTokenLifetime:   c.RefreshTokenLifetime,
			InitiateLoginUri:       c.InitiateLoginURI,
			DefaultScopes:          c.DefaultScopes,
			Expiry:                 connectorExpiryToProto(c.Expiry),
		},
	}, nil
}

func (d dexAPI) CreateClient(ctx context.Context, req *api.CreateClientReq) (*api.CreateClientResp, error) {
	if req.Client == nil {
		return nil, errors.New("no client supplied")
	}

	if req.Client.Id == "" {
		req.Client.Id = storage.NewID()
	}
	if req.Client.Secret == "" && !req.Client.Public {
		req.Client.Secret = storage.NewID() + storage.NewID()
	}

	if err := storage.ValidateRefreshTokenLifetime(req.Client.RefreshTokenLifetime); err != nil {
		return nil, err
	}
	if err := storage.ValidateGrantTypes(req.Client.GrantTypes); err != nil {
		return nil, err
	}
	if err := storage.ValidateDefaultScopes(req.Client.DefaultScopes); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	expiry := connectorExpiryFromProto(req.Client.Expiry)
	if err := d.expiry.Validate(expiry); err != nil {
		return nil, fmt.Errorf("invalid expiry: %v", err)
	}

	c := storage.Client{
		ID:                     req.Client.Id,
		Secret:                 req.Client.Secret,
		RedirectURIs:           req.Client.RedirectUris,
		TrustedPeers:           req.Client.TrustedPeers,
		Public:                 req.Client.Public,
		Name:                   req.Client.Name,
		LogoURL:                req.Client.LogoUrl,
		AllowedConnectors:      req.Client.AllowedConnectors,
		GrantTypes:             req.Client.GrantTypes,
		SSOSharedWith:          req.Client.SsoSharedWith,
		BackchannelLogoutURI:   req.Client.BackchannelLogoutUri,
		PostLogoutRedirectURIs: req.Client.PostLogoutRedirectUris,
		RefreshTokenLifetime:   req.Client.RefreshTokenLifetime,
		InitiateLoginURI:       req.Client.InitiateLoginUri,
		DefaultScopes:          req.Client.DefaultScopes,
		Expiry:                 expiry,
	}
	if err := d.checkURIs(c); err != nil {
		return nil, err
	}
	if err := d.s.CreateClient(ctx, c); err != nil {
		if err == storage.ErrAlreadyExists {
			return &api.CreateClientResp{AlreadyExists: true}, nil
		}
		d.logger.Error("failed to create client", "err", err)
		return nil, fmt.Errorf("create client: %v", err)
	}

	return &api.CreateClientResp{
		Client: req.Client,
	}, nil
}

// checkURIs refuses a client with a URI Dex can't use.
func (d dexAPI) checkURIs(c storage.Client) error {
	if err := c.ValidateURIs(); err != nil {
		return err
	}
	if uris := c.URIsWithFragment(); len(uris) > 0 {
		d.logger.Warn("client URIs should not have a fragment", "client_id", c.ID, "uris", uris)
	}
	return nil
}

func (d dexAPI) UpdateClient(ctx context.Context, req *api.UpdateClientReq) (*api.UpdateClientResp, error) {
	if req.Id == "" {
		return nil, errors.New("update client: no client ID supplied")
	}
	if err := storage.ValidateRefreshTokenLifetime(req.GetRefreshTokenLifetime()); err != nil {
		return nil, err
	}
	if err := storage.ValidateGrantTypes(req.GetGrantTypes().GetGrantTypes()); err != nil {
		return nil, err
	}
	var newExpiry *storage.ConnectorExpiry
	if req.NewExpiry != nil {
		newExpiry = connectorExpiryFromProto(req.NewExpiry.Value)
		if err := d.expiry.Validate(newExpiry); err != nil {
			return nil, fmt.Errorf("invalid expiry: %v", err)
		}
	}
	// A new_* field replaces the plain one, as in the update below.
	redirectURIs, postLogoutRedirectURIs := req.RedirectUris, req.PostLogoutRedirectUris
	if req.NewRedirectUris != nil {
		redirectURIs = req.NewRedirectUris.Values
	}
	if req.NewPostLogoutRedirectUris != nil {
		postLogoutRedirectURIs = req.NewPostLogoutRedirectUris.Values
	}
	// Only the URIs of this request are checked, so that a client stored with a
	// URI that is refused now can still get its other fields updated.
	if err := d.checkURIs(storage.Client{
		ID:                     req.Id,
		RedirectURIs:           redirectURIs,
		PostLogoutRedirectURIs: postLogoutRedirectURIs,
		BackchannelLogoutURI:   req.GetBackchannelLogoutUri(),
		InitiateLoginURI:       req.GetInitiateLoginUri(),
	}); err != nil {
		return nil, err
	}
	if err := storage.ValidateDefaultScopes(req.GetNewDefaultScopes().GetValues()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	err := d.s.UpdateClient(ctx, req.Id, func(old storage.Client) (storage.Client, error) {
		// The new_* fields carry explicit presence: when set they are applied
		// as given (an empty list clears the field), and when absent the
		// matching plain field keeps its behavior.
		if req.NewRedirectUris != nil {
			old.RedirectURIs = req.NewRedirectUris.Values
		} else if req.RedirectUris != nil {
			old.RedirectURIs = req.RedirectUris
		}
		if req.NewTrustedPeers != nil {
			old.TrustedPeers = req.NewTrustedPeers.Values
		} else if req.TrustedPeers != nil {
			old.TrustedPeers = req.TrustedPeers
		}
		if req.Name != "" {
			old.Name = req.Name
		}
		if req.NewLogoUrl != nil {
			old.LogoURL = req.GetNewLogoUrl()
		} else if req.LogoUrl != "" {
			old.LogoURL = req.LogoUrl
		}
		if req.NewAllowedConnectors != nil {
			old.AllowedConnectors = req.NewAllowedConnectors.Values
		} else if req.AllowedConnectors != nil {
			old.AllowedConnectors = req.AllowedConnectors
		}
		if req.GrantTypes != nil {
			old.GrantTypes = req.GrantTypes.GrantTypes
		}
		if req.NewSsoSharedWith != nil {
			old.SSOSharedWith = req.NewSsoSharedWith.Values
			// ssoSharedWith distinguishes nil (use the configured default)
			// from an empty slice (share with no one), and proto3 never
			// encodes an empty list: a present-but-empty new_sso_shared_with
			// must store the latter.
			if old.SSOSharedWith == nil {
				old.SSOSharedWith = []string{}
			}
		} else if req.SsoSharedWith != nil {
			old.SSOSharedWith = req.SsoSharedWith
		}
		// Explicit presence, so that sending an empty string clears the URI rather
		// than being indistinguishable from not mentioning it.
		if req.BackchannelLogoutUri != nil {
			old.BackchannelLogoutURI = req.GetBackchannelLogoutUri()
		}
		if req.NewPostLogoutRedirectUris != nil {
			old.PostLogoutRedirectURIs = req.NewPostLogoutRedirectUris.Values
		} else if req.PostLogoutRedirectUris != nil {
			old.PostLogoutRedirectURIs = req.PostLogoutRedirectUris
		}
		if req.RefreshTokenLifetime != nil {
			old.RefreshTokenLifetime = req.GetRefreshTokenLifetime()
		}
		if req.InitiateLoginUri != nil {
			old.InitiateLoginURI = req.GetInitiateLoginUri()
		}
		if req.NewDefaultScopes != nil {
			old.DefaultScopes = req.NewDefaultScopes.Values
		}
		if req.NewExpiry != nil {
			old.Expiry = newExpiry
		}
		return old, nil
	})
	if err != nil {
		if err == storage.ErrNotFound {
			return &api.UpdateClientResp{NotFound: true}, nil
		}
		d.logger.Error("failed to update the client", "err", err)
		return nil, fmt.Errorf("update client: %v", err)
	}
	return &api.UpdateClientResp{}, nil
}

func (d dexAPI) DeleteClient(ctx context.Context, req *api.DeleteClientReq) (*api.DeleteClientResp, error) {
	err := d.s.DeleteClient(ctx, req.Id)
	if err != nil {
		if err == storage.ErrNotFound {
			return &api.DeleteClientResp{NotFound: true}, nil
		}
		d.logger.Error("failed to delete client", "err", err)
		return nil, fmt.Errorf("delete client: %v", err)
	}
	return &api.DeleteClientResp{}, nil
}

func (d dexAPI) ListClients(ctx context.Context, req *api.ListClientReq) (*api.ListClientResp, error) {
	clientList, err := d.s.ListClients(ctx)
	if err != nil {
		d.logger.Error("failed to list clients", "err", err)
		return nil, fmt.Errorf("list clients: %v", err)
	}

	clients := make([]*api.ClientInfo, 0, len(clientList))
	for _, client := range clientList {
		c := api.ClientInfo{
			Id:                     client.ID,
			Name:                   client.Name,
			RedirectUris:           client.RedirectURIs,
			TrustedPeers:           client.TrustedPeers,
			Public:                 client.Public,
			LogoUrl:                client.LogoURL,
			AllowedConnectors:      client.AllowedConnectors,
			GrantTypes:             client.GrantTypes,
			SsoSharedWith:          client.SSOSharedWith,
			BackchannelLogoutUri:   client.BackchannelLogoutURI,
			PostLogoutRedirectUris: client.PostLogoutRedirectURIs,
			RefreshTokenLifetime:   client.RefreshTokenLifetime,
			InitiateLoginUri:       client.InitiateLoginURI,
			DefaultScopes:          client.DefaultScopes,
			Expiry:                 connectorExpiryToProto(client.Expiry),
		}
		clients = append(clients, &c)
	}

	return &api.ListClientResp{
		Clients: clients,
	}, nil
}
