package grants

import (
	"net/http"

	"github.com/dexidp/dex/server/oauth2"
)

// checkImpersonation refuses an exchange without an actor token that would lose
// what the subject token says about actors: the act claim of a token that is
// already delegated (RFC 8693 §4.1), or a may_act claim (§4.4) that does not
// authorize the client, which becomes the actor.
func checkImpersonation(claims map[string]any, clientID string) *oauth2.Error {
	if claims["act"] != nil {
		return &oauth2.Error{Type: oauth2.InvalidRequest, Description: "delegated subject tokens require an actor_token", Status: http.StatusBadRequest}
	}
	if mayAct, ok := claims["may_act"]; ok && !mayActNamesClient(mayAct, clientID) {
		return &oauth2.Error{Type: oauth2.InvalidRequest, Description: "actor is not authorized by the subject token's may_act claim", Status: http.StatusBadRequest}
	}
	return nil
}

// mayActInformational are may_act members that describe the authorized party
// without identifying it (RFC 8693 §4.4 gives email as an example).
var mayActInformational = map[string]bool{"email": true, "email_verified": true, "name": true, "preferred_username": true}

// mayActNamesClient reports whether may_act identifies its party by client_id
// alone and names clientID. RFC 8693 §4.4 leaves matching to the authorization
// server. A sub could only be proven by an actor token, and any other member may
// identify a party Dex does not know, so both refuse.
func mayActNamesClient(mayAct any, clientID string) bool {
	members, ok := mayAct.(map[string]any)
	if !ok {
		return false
	}
	for name := range members {
		if name != "client_id" && !mayActInformational[name] {
			return false
		}
	}
	return members["client_id"] == clientID
}
