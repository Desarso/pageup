package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/desarso/pageup/internal/api"
	"github.com/desarso/pageup/internal/protocol"
)

type accessPolicy struct {
	Visibility   string
	AllowAllKeys bool
	SharedWith   []string
}

func (policy accessPolicy) normalized() accessPolicy {
	visibility := policy.Visibility
	if visibility == "" {
		visibility = api.VisibilityPublic
	}
	if visibility != api.VisibilityPrivate {
		return accessPolicy{Visibility: api.VisibilityPublic}
	}
	if policy.AllowAllKeys {
		return accessPolicy{Visibility: api.VisibilityPrivate, AllowAllKeys: true}
	}
	var shared []string
	if len(policy.SharedWith) > 0 {
		shared = append([]string(nil), policy.SharedWith...)
		sort.Strings(shared)
		shared = slices.Compact(shared)
	}
	return accessPolicy{
		Visibility: api.VisibilityPrivate,
		SharedWith: shared,
	}
}

func (policy accessPolicy) isPrivate() bool {
	return policy.Visibility == api.VisibilityPrivate
}

func (policy accessPolicy) effectiveVisibility() string {
	if policy.isPrivate() {
		return api.VisibilityPrivate
	}
	return api.VisibilityPublic
}

func (policy accessPolicy) valid() bool {
	switch policy.Visibility {
	case "", api.VisibilityPublic:
		return !policy.AllowAllKeys && len(policy.SharedWith) == 0
	case api.VisibilityPrivate:
		if policy.AllowAllKeys && len(policy.SharedWith) > 0 {
			return false
		}
		for _, id := range policy.SharedWith {
			if strings.TrimSpace(id) == "" {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func (policy accessPolicy) equal(other accessPolicy) bool {
	left := policy.normalized()
	right := other.normalized()
	return left.Visibility == right.Visibility &&
		left.AllowAllKeys == right.AllowAllKeys &&
		slices.Equal(left.SharedWith, right.SharedWith)
}

func (server *Server) canRead(key api.Key, ownerKeyID string, policy accessPolicy) bool {
	if !policy.isPrivate() {
		return true
	}
	if key.ID == ownerKeyID || key.Role == RoleAdmin || policy.AllowAllKeys {
		return true
	}
	return slices.Contains(policy.SharedWith, key.ID)
}

func isAllRecipient(selector string) bool {
	return strings.EqualFold(selector, "all") || selector == "*"
}

func (server *Server) resolveAccess(input api.AccessRequest) (accessPolicy, error) {
	if len(input.AddRecipients) > 0 || len(input.RemoveRecipients) > 0 {
		return accessPolicy{}, errors.New("add_recipients and remove_recipients cannot be used when creating an item")
	}
	visibility := strings.ToLower(strings.TrimSpace(input.Visibility))
	if visibility == "" {
		if input.AllowAllKeys || len(input.Recipients) > 0 {
			visibility = api.VisibilityPrivate
		} else {
			visibility = api.VisibilityPublic
		}
	}
	switch visibility {
	case api.VisibilityPublic:
		if input.AllowAllKeys || len(input.Recipients) > 0 {
			return accessPolicy{}, errors.New("public visibility cannot be combined with recipients")
		}
		return accessPolicy{Visibility: api.VisibilityPublic}, nil
	case api.VisibilityPrivate:
		allowAll := input.AllowAllKeys
		seen := make(map[string]struct{}, len(input.Recipients))
		for _, raw := range input.Recipients {
			selector := strings.TrimSpace(raw)
			if selector == "" {
				return accessPolicy{}, errors.New("recipient cannot be empty")
			}
			if isAllRecipient(selector) {
				allowAll = true
				continue
			}
			key, err := server.keys.ResolveRecipient(selector)
			if err != nil {
				return accessPolicy{}, err
			}
			seen[key.ID] = struct{}{}
		}
		if allowAll {
			return accessPolicy{Visibility: api.VisibilityPrivate, AllowAllKeys: true}, nil
		}
		shared := make([]string, 0, len(seen))
		for id := range seen {
			shared = append(shared, id)
		}
		sort.Strings(shared)
		return accessPolicy{Visibility: api.VisibilityPrivate, SharedWith: shared}, nil
	default:
		return accessPolicy{}, fmt.Errorf("invalid visibility %q (must be public or private)", input.Visibility)
	}
}

func (server *Server) applyAccessUpdate(current accessPolicy, input api.AccessRequest) (accessPolicy, error) {
	incremental := len(input.AddRecipients) > 0 || len(input.RemoveRecipients) > 0
	if !incremental {
		return server.resolveAccess(input)
	}
	visibility := strings.ToLower(strings.TrimSpace(input.Visibility))
	if visibility != "" && visibility != api.VisibilityPrivate {
		return accessPolicy{}, errors.New("public visibility cannot be combined with add or remove recipients")
	}
	if input.AllowAllKeys || len(input.Recipients) > 0 {
		return accessPolicy{}, errors.New("cannot combine --to with --add or --remove")
	}

	next := current.normalized()
	next.Visibility = api.VisibilityPrivate
	allowed := make(map[string]struct{}, len(next.SharedWith))
	for _, id := range next.SharedWith {
		allowed[id] = struct{}{}
	}

	for _, raw := range input.RemoveRecipients {
		selector := strings.TrimSpace(raw)
		if selector == "" {
			return accessPolicy{}, errors.New("recipient cannot be empty")
		}
		if isAllRecipient(selector) {
			next.AllowAllKeys = false
			continue
		}
		if _, exists := allowed[selector]; exists {
			delete(allowed, selector)
			continue
		}
		key, err := server.keys.ResolveRecipient(selector)
		if err != nil {
			return accessPolicy{}, err
		}
		delete(allowed, key.ID)
	}

	for _, raw := range input.AddRecipients {
		selector := strings.TrimSpace(raw)
		if selector == "" {
			return accessPolicy{}, errors.New("recipient cannot be empty")
		}
		if isAllRecipient(selector) {
			next.AllowAllKeys = true
			clear(allowed)
			continue
		}
		if next.AllowAllKeys {
			return accessPolicy{}, errors.New("access already allows all authorized keys; use --to to restrict to specific keys or --remove all first")
		}
		key, err := server.keys.ResolveRecipient(selector)
		if err != nil {
			return accessPolicy{}, err
		}
		allowed[key.ID] = struct{}{}
	}

	if next.AllowAllKeys {
		next.SharedWith = nil
		return next, nil
	}
	shared := make([]string, 0, len(allowed))
	for id := range allowed {
		shared = append(shared, id)
	}
	sort.Strings(shared)
	next.SharedWith = shared
	return next, nil
}

func (server *Server) parsePrivateUploadAccess(request *http.Request) (accessPolicy, error) {
	header := request.Header.Get(protocol.HeaderAccess)
	if header == "" {
		return accessPolicy{Visibility: api.VisibilityPrivate}, nil
	}
	var input api.AccessRequest
	if err := protocol.DecodeAccessHeader(header, &input); err != nil {
		return accessPolicy{}, err
	}
	if strings.TrimSpace(input.Visibility) == "" {
		input.Visibility = api.VisibilityPrivate
	}
	policy, err := server.resolveAccess(input)
	if err != nil {
		return accessPolicy{}, err
	}
	if !policy.isPrivate() {
		return accessPolicy{}, errors.New("private upload endpoint requires private visibility")
	}
	return policy, nil
}

func (server *Server) parsePrivateUpdateAccess(request *http.Request) (api.AccessRequest, error) {
	header := request.Header.Get(protocol.HeaderAccess)
	if header == "" {
		return api.AccessRequest{}, errors.New(protocol.HeaderAccess + " header is required")
	}
	var input api.AccessRequest
	if err := protocol.DecodeAccessHeader(header, &input); err != nil {
		return api.AccessRequest{}, err
	}
	return input, nil
}

func (server *Server) formatAccessResponse(id, kind, targetURL, name, ownerKeyID string, policy accessPolicy, revision uint64) api.AccessResponse {
	normalized := policy.normalized()
	ownerName := ""
	if owner, ok := server.keys.Get(ownerKeyID); ok {
		ownerName = owner.Name
	}
	var shared []api.AccessKey
	if len(normalized.SharedWith) > 0 {
		shared = make([]api.AccessKey, 0, len(normalized.SharedWith))
		for _, keyID := range normalized.SharedWith {
			entry := api.AccessKey{ID: keyID}
			if key, ok := server.keys.Get(keyID); ok {
				entry.Name = key.Name
			}
			shared = append(shared, entry)
		}
	}
	return api.AccessResponse{
		ID:           id,
		Kind:         kind,
		URL:          targetURL,
		Name:         name,
		OwnerKeyID:   ownerKeyID,
		OwnerName:    ownerName,
		Visibility:   normalized.Visibility,
		AllowAllKeys: normalized.AllowAllKeys,
		SharedWith:   shared,
		Revision:     revision,
	}
}

func (server *Server) handleFileAccess(writer http.ResponseWriter, request *http.Request) {
	id := strings.TrimPrefix(request.URL.EscapedPath(), "/api/access/files/")
	if !protocol.IsUUIDv7(id) {
		http.NotFound(writer, request)
		return
	}
	switch request.Method {
	case http.MethodGet:
		key, _, ok := server.authorize(writer, request, nil, false)
		if !ok {
			return
		}
		metadata, err := server.readFileMetadata(id)
		if !server.allowFileChange(writer, id, key, metadata, err) {
			return
		}
		writeJSON(writer, http.StatusOK, server.formatAccessResponse(
			metadata.ID,
			"file",
			server.fileURL(request, metadata),
			metadata.Name,
			metadata.OwnerKeyID,
			metadata.access(),
			metadata.Revision,
		))
	case http.MethodPut:
		body, ok := readBody(writer, request, 64<<10)
		if !ok {
			return
		}
		key, _, ok := server.authorize(writer, request, body, false)
		if !ok {
			return
		}
		var input api.AccessRequest
		if err := json.Unmarshal(body, &input); err != nil {
			writeError(writer, http.StatusBadRequest, "invalid JSON request")
			return
		}
		server.files.Lock()
		metadata, err := server.readFileMetadata(id)
		if !server.allowFileChange(writer, id, key, metadata, err) {
			server.files.Unlock()
			return
		}
		next, err := server.applyAccessUpdate(metadata.access(), input)
		if err != nil {
			server.files.Unlock()
			writeError(writer, http.StatusBadRequest, err.Error())
			return
		}
		updated := metadata
		if !metadata.access().equal(next) {
			updated.setAccess(next)
			updated.UpdatedAt = server.config.Now().UTC()
			updated.Revision++
			if _, err := server.writeFileMetadata(updated, false); err != nil {
				server.files.Unlock()
				server.config.Logger.Error("write file metadata", "file_id", id, "error", err)
				writeError(writer, http.StatusInternalServerError, "could not update file access")
				return
			}
		}
		server.files.Unlock()
		writeJSON(writer, http.StatusOK, server.formatAccessResponse(
			updated.ID,
			"file",
			server.fileURL(request, updated),
			updated.Name,
			updated.OwnerKeyID,
			updated.access(),
			updated.Revision,
		))
	default:
		writer.Header().Set("Allow", "GET, PUT")
		writeError(writer, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (server *Server) handlePageAccess(writer http.ResponseWriter, request *http.Request) {
	id := strings.TrimPrefix(request.URL.EscapedPath(), "/api/access/pages/")
	if !protocol.IsUUIDv7(id) {
		http.NotFound(writer, request)
		return
	}
	switch request.Method {
	case http.MethodGet:
		key, _, ok := server.authorize(writer, request, nil, false)
		if !ok {
			return
		}
		kind, metadata, err := server.readPageAccess(id, key)
		if errors.Is(err, os.ErrNotExist) {
			writeError(writer, http.StatusNotFound, "page not found")
			return
		}
		if errors.Is(err, errPageForbidden) {
			writeError(writer, http.StatusForbidden, "this key cannot manage access for that page")
			return
		}
		if err != nil {
			server.config.Logger.Error("read page access", "page_id", id, "error", err)
			writeError(writer, http.StatusInternalServerError, "could not read page access")
			return
		}
		writeJSON(writer, http.StatusOK, server.formatAccessResponse(
			metadata.ID,
			string(kind),
			server.pageURL(request, id, kind),
			"",
			metadata.OwnerKeyID,
			metadata.access(),
			metadata.Revision,
		))
	case http.MethodPut:
		body, ok := readBody(writer, request, 64<<10)
		if !ok {
			return
		}
		key, _, ok := server.authorize(writer, request, body, false)
		if !ok {
			return
		}
		var input api.AccessRequest
		if err := json.Unmarshal(body, &input); err != nil {
			writeError(writer, http.StatusBadRequest, "invalid JSON request")
			return
		}
		kind, metadata, err := server.updatePageAccess(id, key, input)
		if errors.Is(err, os.ErrNotExist) {
			writeError(writer, http.StatusNotFound, "page not found")
			return
		}
		if errors.Is(err, errPageForbidden) {
			writeError(writer, http.StatusForbidden, "this key cannot manage access for that page")
			return
		}
		var badAccess *accessInputError
		if errors.As(err, &badAccess) {
			writeError(writer, http.StatusBadRequest, badAccess.Error())
			return
		}
		if err != nil {
			server.config.Logger.Error("update page access", "page_id", id, "error", err)
			writeError(writer, http.StatusInternalServerError, "could not update page access")
			return
		}
		writeJSON(writer, http.StatusOK, server.formatAccessResponse(
			metadata.ID,
			string(kind),
			server.pageURL(request, id, kind),
			"",
			metadata.OwnerKeyID,
			metadata.access(),
			metadata.Revision,
		))
	default:
		writer.Header().Set("Allow", "GET, PUT")
		writeError(writer, http.StatusMethodNotAllowed, "method not allowed")
	}
}

type accessInputError struct {
	err error
}

func (e *accessInputError) Error() string {
	return e.err.Error()
}

func (e *accessInputError) Unwrap() error {
	return e.err
}
