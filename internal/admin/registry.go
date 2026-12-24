// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package admin

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"agentgw/internal/registry"
)

const maxRegistryBody = 16 << 10

type createRegistryAgentRequest struct {
	ID            string `json:"id"`
	ApplicationID string `json:"application_id"`
	DisplayName   string `json:"display_name"`
	Description   string `json:"description"`
}

type updateRegistryAgentRequest struct {
	ApplicationID *string `json:"application_id"`
	DisplayName   *string `json:"display_name"`
	Description   *string `json:"description"`
	Status        *string `json:"status"`
}

func (a *Server) listRegistryAgents(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	limit := 50
	if raw := query.Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 100 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit must be between 1 and 100"})
			return
		}
		limit = parsed
	}
	offset := 0
	if raw := query.Get("offset"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "offset must be a non-negative integer"})
			return
		}
		offset = parsed
	}
	filter := registry.Filter{Query: query.Get("q"), Status: query.Get("status"), Limit: limit, Offset: offset}
	if len(filter.Query) > 128 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "q must be at most 128 characters"})
		return
	}
	if filter.Status != "" && filter.Status != "registered" && filter.Status != "archived" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "status must be registered or archived"})
		return
	}
	agents, err := a.registry.List(r.Context(), a.regTenant, filter)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "agent registry unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"agents": agents, "limit": limit, "offset": offset,
	})
}

func (a *Server) createRegistryAgent(w http.ResponseWriter, r *http.Request) {
	var body createRegistryAgentRequest
	if !decodeRegistryJSON(w, r, &body) {
		return
	}
	agent := registry.Agent{
		ID: body.ID, TenantID: a.regTenant, ApplicationID: body.ApplicationID,
		DisplayName: body.DisplayName, Description: body.Description, Status: "registered",
	}
	created, err := a.registry.Create(r.Context(), agent)
	if err != nil {
		writeRegistryError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (a *Server) getRegistryAgent(w http.ResponseWriter, r *http.Request) {
	agent, err := a.registry.Get(r.Context(), a.regTenant, r.PathValue("id"))
	if err != nil {
		writeRegistryError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, agent)
}

func (a *Server) updateRegistryAgent(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	agent, err := a.registry.Get(r.Context(), a.regTenant, id)
	if err != nil {
		writeRegistryError(w, err)
		return
	}
	var body updateRegistryAgentRequest
	if !decodeRegistryJSON(w, r, &body) {
		return
	}
	if body.ApplicationID != nil {
		agent.ApplicationID = *body.ApplicationID
	}
	if body.DisplayName != nil {
		agent.DisplayName = *body.DisplayName
	}
	if body.Description != nil {
		agent.Description = *body.Description
	}
	if body.Status != nil {
		agent.Status = *body.Status
	}
	updated, err := a.registry.Update(r.Context(), agent)
	if err != nil {
		writeRegistryError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func decodeRegistryJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRegistryBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON request"})
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "request must contain one JSON object"})
		return false
	}
	return true
}

func writeRegistryError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, registry.ErrInvalid):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	case errors.Is(err, registry.ErrAlreadyExists):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	case errors.Is(err, registry.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "agent registry unavailable"})
	}
}
