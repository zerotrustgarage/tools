// Package exonprem handles mailbox steps that a hybrid Exchange customer must
// make with the on-premises Exchange tools (design principle 6, research 4.2,
// runbook 4.3): it detects the customer's mailbox model and runs
// Enable-RemoteMailbox (and, in D5, Set-RemoteMailbox) through a fixed
// script as the signed-in AD account. This file is the contract.
package exonprem

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Model is the customer's mailbox model (runbook 4.3).
type Model string

const (
	ModelUnknown Model = ""
	// ModelCloudOnly: no Exchange organization in AD; the license creates
	// the mailbox and Exchange Online manages it.
	ModelCloudOnly Model = "cloud-only"
	// ModelHybridServer: an Exchange organization with servers; mailboxes
	// are created with Enable-RemoteMailbox on an Exchange server.
	ModelHybridServer Model = "hybrid-server"
	// ModelHybridTools: an Exchange organization with no servers left; the
	// Exchange management tools on a host run Enable-RemoteMailbox.
	ModelHybridTools Model = "hybrid-tools"
)

// ErrNotHybrid reports a mailbox step that does not apply to the model.
var ErrNotHybrid = errors.New("this customer has no on-premises Exchange organization; the license creates the mailbox")

// Detection is what was found in the AD configuration partition.
type Detection struct {
	Model        Model    `json:"model"`
	Organization string   `json:"organization,omitempty"`
	Servers      []string `json:"servers,omitempty"`
	Note         string   `json:"note"`
}

// Result of a mailbox step.
type Result struct {
	Identity             string    `json:"identity"`
	RemoteRoutingAddress string    `json:"remoteRoutingAddress,omitempty"`
	Message              string    `json:"message"`
	Finished             time.Time `json:"finished"`
}

// Mailboxer runs on-premises Exchange recipient steps for one customer.
type Mailboxer interface {
	Detection() Detection
	// EnableRemoteMailbox creates the on-premises remote mailbox object for an
	// existing AD user (identity is the user's UPN or DN), with the
	// remote routing address in the tenant's mail.onmicrosoft.com domain.
	EnableRemoteMailbox(ctx context.Context, identity, remoteRoutingAddress string) (Result, error)
}

// Fake is an in-memory Mailboxer for tests and demo mode.
type Fake struct {
	mu      sync.Mutex
	D       Detection
	Enabled map[string]string // identity to remote routing address
	FailErr error
	Now     func() time.Time
}

func (f *Fake) Detection() Detection { return f.D }

func (f *Fake) EnableRemoteMailbox(ctx context.Context, identity, rra string) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if f.D.Model == ModelCloudOnly || f.D.Model == ModelUnknown {
		return Result{}, ErrNotHybrid
	}
	if f.FailErr != nil {
		return Result{}, f.FailErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Enabled == nil {
		f.Enabled = map[string]string{}
	}
	f.Enabled[identity] = rra
	now := time.Now().UTC()
	if f.Now != nil {
		now = f.Now()
	}
	return Result{Identity: identity, RemoteRoutingAddress: rra, Message: "Remote mailbox enabled", Finished: now}, nil
}

var _ Mailboxer = (*Fake)(nil)
