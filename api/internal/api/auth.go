package api

import (
	"context"
	"errors"
	"log/slog"
	"strings"
)

// authenticate works out who sent the request: a voice key ("gdt_...") or a
// Cognito access token. On failure it returns the response to send instead.
//
// Both kinds are checked against DynamoDB on every request (a strongly
// consistent read), so Restrict, Revoke and Remove take effect on the very
// next tap. A Cognito token alone would stay valid for up to an hour.
func (h *Handler) authenticate(ctx context.Context, headers map[string]string, log *slog.Logger) (*Caller, *response) {
	raw, ok := bearer(headers)
	if !ok {
		return nil, refuse(401, "unauthorized", "send Authorization: Bearer <voice key or access token>")
	}
	if strings.HasPrefix(raw, tokenPrefix) {
		return h.keyCaller(ctx, raw, log)
	}
	return h.personCaller(ctx, raw, log)
}

func (h *Handler) keyCaller(ctx context.Context, raw string, log *slog.Logger) (*Caller, *response) {
	if !validKey(raw) {
		return nil, refuse(401, "unauthorized", "malformed voice key")
	}
	hash := HashToken(raw)
	tok, err := h.Store.LookupToken(ctx, hash)
	if err != nil {
		log.Error("token lookup failed", "err", err)
		return nil, refuse(502, "store_error", "couldn't check the key; try again")
	}
	if tok == nil || tok.Revoked {
		// Same answer for unknown and revoked, so the API doesn't say which.
		return nil, refuse(401, "unauthorized", "unknown or revoked token")
	}
	if tok.Restricted {
		return nil, refuse(403, "restricted", "This phone's garage access is paused. An admin can allow it again in Settings.")
	}
	return &Caller{
		Kind: "key", ID: tok.ID, Name: tok.Name, Owner: tok.Owner, Scope: tok.Scope,
		Source: "voice (" + tok.Name + ")", hash: hash,
	}, nil
}

func (h *Handler) personCaller(ctx context.Context, raw string, log *slog.Logger) (*Caller, *response) {
	if h.Verifier == nil || len(raw) > 8192 {
		return nil, refuse(401, "unauthorized", "unknown token")
	}
	claims, err := h.Verifier.Verify(ctx, raw)
	if errors.Is(err, ErrBadJWT) {
		return nil, refuse(401, "unauthorized", "your sign-in has expired; sign in again")
	}
	if err != nil {
		log.Error("token check failed", "err", err)
		return nil, refuse(502, "auth_error", "couldn't check your sign-in; try again")
	}
	p, err := h.Store.LookupPerson(ctx, claims.Sub)
	if err != nil {
		log.Error("person lookup failed", "err", err)
		return nil, refuse(502, "store_error", "couldn't check your account; try again")
	}
	switch {
	case p == nil:
		return nil, refuse(403, "not_set_up", "Your account isn't set up for this garage yet. Ask an admin.")
	case p.Status == StatusRemoved:
		return nil, refuse(401, "unauthorized", "this account no longer has access")
	case p.Status == StatusRestricted:
		return nil, refuse(403, "restricted", "Your garage access is paused. An admin can allow it again.")
	}
	return &Caller{
		Kind: "person", ID: p.Sub, Name: p.Name, Owner: p.Name, Scope: "operate",
		Admin: claims.InGroup(AdminGroup), Source: "app (" + p.Name + ")", token: raw, person: p,
	}, nil
}

func refuse(status int, code, message string) *response {
	r := errorResponse(status, code, message)
	return &r
}
