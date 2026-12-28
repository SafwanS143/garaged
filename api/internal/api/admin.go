package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/mail"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/events"
)

// The admin routes. route() has already checked that the caller is a signed-in
// person in garage-admins; voice keys never get here.
//
//	GET  /admin/keys                       every voice key (never the secret)
//	POST /admin/keys {name, scope}         a new key, its secret shown once
//	POST /admin/keys/{id}/{action}         restrict | allow | revoke
//	GET  /admin/people                     every person
//	POST /admin/people {name, email, admin} invite someone (Cognito emails them)
//	POST /admin/people/{id}/{action}       restrict | allow | remove
//	DELETE /admin/people/{id}/lan-keys/{key}  remove one of their LAN passkeys (lan.go)
//
// Restrict and allow undo each other. Revoke and remove are permanent.
func (h *Handler) admin(ctx context.Context, req events.APIGatewayV2HTTPRequest, c *Caller, log *slog.Logger) response {
	id, action := req.PathParameters["id"], req.PathParameters["action"]
	switch req.RouteKey {
	case "GET /admin/keys":
		return h.listKeys(ctx, log)
	case "POST /admin/keys":
		return h.createKey(ctx, req, c, log)
	case "POST /admin/keys/{id}/{action}":
		return h.keyAction(ctx, id, action, c, log)
	case "GET /admin/people":
		return h.listPeople(ctx, c, log)
	case "POST /admin/people":
		return h.invite(ctx, req, c, log)
	case "POST /admin/people/{id}/{action}":
		return h.personAction(ctx, id, action, c, log)
	case "DELETE /admin/people/{id}/lan-keys/{key}":
		return h.adminRemoveLanKey(ctx, id, req.PathParameters["key"], c, log)
	}
	return errorResponse(404, "no_route", "no such route")
}

// -- voice keys -------------------------------------------------------------------

func keyStatus(t Token) string {
	switch {
	case t.Revoked:
		return StatusRevoked
	case t.Restricted:
		return StatusRestricted
	}
	return StatusActive
}

func (h *Handler) listKeys(ctx context.Context, log *slog.Logger) response {
	tokens, err := h.Store.ListTokens(ctx)
	if err != nil {
		log.Error("list keys failed", "err", err)
		return errorResponse(502, "store_error", "couldn't list the keys; try again")
	}
	sort.Slice(tokens, func(i, j int) bool { return tokens[i].CreatedAt < tokens[j].CreatedAt })
	out := make([]map[string]any, 0, len(tokens))
	for _, t := range tokens {
		out = append(out, map[string]any{
			"id": t.ID, "name": t.Name, "owner": t.Owner, "scope": t.Scope,
			"status": keyStatus(t), "created_at": t.CreatedAt, "last_used_at": t.LastUsedAt,
		})
	}
	return jsonResponse(200, map[string]any{"keys": out})
}

func (h *Handler) createKey(ctx context.Context, req events.APIGatewayV2HTTPRequest, c *Caller, log *slog.Logger) response {
	var body struct {
		Name  string `json:"name"`
		Owner string `json:"owner"`
		Scope string `json:"scope"`
	}
	if msg := readJSON(req, &body); msg != "" {
		return errorResponse(400, "bad_request", msg)
	}
	name, ok := CleanName(body.Name)
	if !ok {
		return errorResponse(400, "bad_request", "name: 1-40 letters, digits, spaces and _ . ' -")
	}
	if body.Scope == "" {
		body.Scope = "operate"
	}
	if scopes[body.Scope] == nil {
		return errorResponse(400, "bad_request", "scope must be operate or close-only")
	}
	owner, ok := CleanName(body.Owner)
	if !ok {
		owner = name
	}
	secret, hash, id := NewToken()
	now := h.now()
	t := Token{Hash: hash, ID: id, Name: name, Owner: owner, Scope: body.Scope, CreatedAt: now.UTC().Format(time.RFC3339)}
	if err := h.Store.PutToken(ctx, t); err != nil {
		log.Error("put key failed", "err", err)
		return errorResponse(502, "store_error", "couldn't save the key; try again")
	}
	h.auditAdmin(ctx, c, "key.create", id, name+" ("+body.Scope+")", log)
	return jsonResponse(201, map[string]any{
		"id": id, "name": name, "owner": owner, "scope": body.Scope, "status": StatusActive,
		"created_at": t.CreatedAt,
		"secret":     secret, // the only time it is ever shown
	})
}

func (h *Handler) keyAction(ctx context.Context, id, action string, c *Caller, log *slog.Logger) response {
	status, ok := map[string]string{"restrict": StatusRestricted, "allow": StatusActive, "revoke": StatusRevoked}[action]
	if !ok {
		return errorResponse(404, "no_route", "action must be restrict, allow or revoke")
	}
	err := h.Store.SetTokenStatus(ctx, id, status, h.now())
	switch {
	case errors.Is(err, ErrNotFound):
		return errorResponse(404, "no_key", "no such key, or it was already revoked")
	case err != nil:
		log.Error("key status failed", "err", err, "key", id)
		return errorResponse(502, "store_error", "couldn't change the key; try again")
	}
	h.auditAdmin(ctx, c, "key."+action, id, "", log)
	return jsonResponse(200, map[string]any{"id": id, "status": status})
}

// -- people ---------------------------------------------------------------------------

func (h *Handler) listPeople(ctx context.Context, c *Caller, log *slog.Logger) response {
	people, err := h.Store.ListPeople(ctx)
	if err != nil {
		log.Error("list people failed", "err", err)
		return errorResponse(502, "store_error", "couldn't list people; try again")
	}
	sort.Slice(people, func(i, j int) bool { return people[i].CreatedAt < people[j].CreatedAt })
	out := make([]map[string]any, 0, len(people))
	for _, p := range people {
		out = append(out, map[string]any{
			"id": p.Sub, "name": p.Name, "email": p.Email, "role": p.Role,
			"status": p.Status, "you": p.Sub == c.ID, "created_at": p.CreatedAt,
			"lan_keys": publicLanKeys(p.LanKeys),
		})
	}
	return jsonResponse(200, map[string]any{"people": out})
}

func (h *Handler) invite(ctx context.Context, req events.APIGatewayV2HTTPRequest, c *Caller, log *slog.Logger) response {
	var body struct {
		Name  string `json:"name"`
		Email string `json:"email"`
		Admin bool   `json:"admin"`
	}
	if msg := readJSON(req, &body); msg != "" {
		return errorResponse(400, "bad_request", msg)
	}
	name, ok := CleanName(body.Name)
	if !ok {
		return errorResponse(400, "bad_request", "name: 1-40 letters, digits, spaces and _ . ' -")
	}
	email := strings.ToLower(strings.TrimSpace(body.Email))
	if a, err := mail.ParseAddress(email); err != nil || a.Address != email || len(email) > 254 {
		return errorResponse(400, "bad_request", "that email address doesn't look right")
	}
	if h.Directory == nil {
		return errorResponse(501, "not_configured", "people can't be added here")
	}
	role := RoleFamily
	if body.Admin {
		role = RoleAdmin
	}
	sub, err := h.Directory.Invite(ctx, email, name, role)
	if errors.Is(err, ErrExists) {
		// Someone who was removed, or an invite that failed half-way: neither
		// can sign in, so start over. Anyone who still has access is refused.
		people, lerr := h.Store.ListPeople(ctx)
		if lerr != nil {
			log.Error("list people failed", "err", lerr)
			return errorResponse(502, "store_error", "couldn't check who has that email; try again")
		}
		if !hasAccess(people, email) {
			sub, err = h.Directory.Replace(ctx, email, name, role)
		}
	}
	switch {
	case errors.Is(err, ErrExists):
		return errorResponse(409, "exists", "someone with that email already has an account")
	case err != nil:
		log.Error("invite failed", "err", err)
		return errorResponse(502, "directory_error", "couldn't create the account; try again")
	}
	p := Person{Sub: sub, Name: name, Email: email, Role: role, Status: StatusActive, CreatedAt: h.now().UTC().Format(time.RFC3339)}
	if err := h.Store.PutPerson(ctx, p); err != nil {
		log.Error("put person failed", "err", err, "person", sub)
		return errorResponse(502, "store_error", "the account was made but not saved here; try again")
	}
	h.auditAdmin(ctx, c, "person.add", sub, name+" ("+role+")", log)
	return jsonResponse(201, map[string]any{
		"id": sub, "name": name, "email": email, "role": role, "status": StatusActive,
		"message": "Cognito has emailed " + name + " a temporary password",
	})
}

// hasAccess: someone with this email is on the list and not removed.
func hasAccess(people []Person, email string) bool {
	return slices.ContainsFunc(people, func(p Person) bool {
		return strings.EqualFold(p.Email, email) && p.Status != StatusRemoved
	})
}

func (h *Handler) personAction(ctx context.Context, id, action string, c *Caller, log *slog.Logger) response {
	status, ok := map[string]string{"restrict": StatusRestricted, "allow": StatusActive, "remove": StatusRemoved}[action]
	if !ok {
		return errorResponse(404, "no_route", "action must be restrict, allow or remove")
	}
	if id == c.ID {
		return errorResponse(400, "bad_request", "you can't restrict or remove yourself")
	}
	if status == StatusRemoved && h.Directory != nil {
		if err := h.Directory.Disable(ctx, id); err != nil && !errors.Is(err, ErrNotFound) {
			log.Error("disable failed", "err", err, "person", id)
			return errorResponse(502, "directory_error", "couldn't sign them out; try again")
		}
	}
	err := h.Store.SetPersonStatus(ctx, id, status, h.now())
	switch {
	case errors.Is(err, ErrNotFound):
		return errorResponse(404, "no_person", "no such person, or they were already removed")
	case err != nil:
		log.Error("person status failed", "err", err, "person", id)
		return errorResponse(502, "store_error", "couldn't change their access; try again")
	}
	h.auditAdmin(ctx, c, "person."+action, id, "", log)
	// The Pi's copy of the list changes with it (home access, lan.go).
	published := h.publishACL(ctx, "person "+action, log)
	return jsonResponse(200, map[string]any{"id": id, "status": status, "published": published})
}

// -- me -------------------------------------------------------------------------------

// getMe says who the caller is and, for a person, how many passkeys they
// have (null if Cognito won't say: a sign-in from before the app asked for
// the scope that allows it).
func (h *Handler) getMe(ctx context.Context, c *Caller, log *slog.Logger) response {
	body := map[string]any{"kind": c.Kind, "name": c.Name, "admin": c.Admin, "door": h.Cfg.Door, "passkeys": nil,
		"google_home": h.Google != nil}
	if c.person != nil {
		body["google_pin"] = c.person.GooglePIN != ""
		body["lan_keys"] = publicLanKeys(c.person.LanKeys)
		body["cats"] = catAlertsBody(c.person.Cats)
	}
	body["home_access"] = h.LanRPID != ""
	if c.Kind == "person" && h.Directory != nil {
		if n, err := h.Directory.Passkeys(ctx, c.token); err == nil {
			body["passkeys"] = n
		} else {
			log.Info("passkeys unknown", "err", err)
		}
	}
	return jsonResponse(200, body)
}

// -- activity -----------------------------------------------------------------------

func (h *Handler) getEvents(ctx context.Context, c *Caller, log *slog.Logger) response {
	// Who was home and when: not for a key that sits in a phone's shortcuts.
	if c.Kind != "person" {
		return errorResponse(403, "forbidden", "activity is only in the app")
	}
	evs, err := h.Store.ListEvents(ctx, h.Cfg.Door, 50)
	if err != nil {
		log.Error("list events failed", "err", err)
		return errorResponse(502, "store_error", "couldn't read the activity log; try again")
	}
	sort.SliceStable(evs, func(i, j int) bool { return evs[i].At > evs[j].At })
	if len(evs) > 50 {
		evs = evs[:50]
	}
	for i := range evs { // the bucket has deleted it by now
		if evs[i].Photo != "" && unixSeconds(h.now())-evs[i].At > catPhotoDays*86400 {
			evs[i].Photo = ""
		}
	}
	return jsonResponse(200, map[string]any{"events": evs})
}

// -- helpers --------------------------------------------------------------------------

func (h *Handler) auditAdmin(ctx context.Context, c *Caller, action, target, detail string, log *slog.Logger) {
	rec := AdminRecord{ID: "a" + h.newID()[1:], Actor: c.Name, Action: action, Target: target, Detail: detail, At: h.now()}
	if err := h.Store.AuditAdmin(ctx, rec); err != nil {
		log.Error("admin audit failed", "err", err, "action", action)
	}
}

// readJSON decodes a small JSON body into v, or returns what's wrong.
func readJSON(req events.APIGatewayV2HTTPRequest, v any) string {
	body := []byte(req.Body)
	if req.IsBase64Encoded {
		var err error
		if body, err = base64.StdEncoding.DecodeString(req.Body); err != nil {
			return "body isn't valid base64"
		}
	}
	if len(body) > 2048 {
		return "body too big"
	}
	if err := json.Unmarshal(body, v); err != nil {
		return "body must be a JSON object"
	}
	return ""
}
