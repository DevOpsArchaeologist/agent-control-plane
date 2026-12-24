// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

// Package registry stores tenant-scoped agent catalog metadata.
package registry

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

var (
	// ErrNotFound indicates that an agent is absent from the requested tenant.
	ErrNotFound = errors.New("registry agent not found")
	// ErrAlreadyExists indicates that the tenant already has an agent with this ID.
	ErrAlreadyExists = errors.New("registry agent already exists")
	// ErrInvalid indicates that catalog metadata failed validation.
	ErrInvalid = errors.New("invalid registry agent")
)

var identifier = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// Agent is catalog metadata. It does not configure runtime credentials or
// gateway permissions.
type Agent struct {
	ID            string    `json:"id"`
	TenantID      string    `json:"tenant_id"`
	ApplicationID string    `json:"application_id"`
	DisplayName   string    `json:"display_name"`
	Description   string    `json:"description,omitempty"`
	Status        string    `json:"status"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// Filter selects one tenant's catalog entries.
type Filter struct {
	Query  string
	Status string
	Limit  int
	Offset int
}

// Store is the persistent catalog API used by the operator service.
type Store interface {
	Create(context.Context, Agent) (Agent, error)
	Get(context.Context, string, string) (Agent, error)
	List(context.Context, string, Filter) ([]Agent, error)
	Update(context.Context, Agent) (Agent, error)
}

// Validate checks fields accepted from operator API requests.
func Validate(a Agent) error {
	if !identifier.MatchString(a.ID) {
		return fmt.Errorf("%w: id must be 1-128 letters, digits, dot, underscore, colon or hyphen", ErrInvalid)
	}
	if !identifier.MatchString(a.TenantID) {
		return fmt.Errorf("%w: tenant_id is invalid", ErrInvalid)
	}
	if !identifier.MatchString(a.ApplicationID) {
		return fmt.Errorf("%w: application_id is invalid", ErrInvalid)
	}
	if strings.TrimSpace(a.DisplayName) == "" || len(a.DisplayName) > 160 {
		return fmt.Errorf("%w: display_name must contain 1-160 characters", ErrInvalid)
	}
	if len(a.Description) > 4000 {
		return fmt.Errorf("%w: description must be at most 4000 characters", ErrInvalid)
	}
	if a.Status != "registered" && a.Status != "archived" {
		return fmt.Errorf("%w: status must be registered or archived", ErrInvalid)
	}
	return nil
}
