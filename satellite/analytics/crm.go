// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package analytics

// CRM keeps user contacts up to date in an external CRM / marketing system.
// Implementations must not block. HubSpotEvents is the default one.
type CRM interface {
	CreateUser(fields TrackCreateUserFields)
	JoinPlacementWaitlist(fields TrackJoinPlacementWaitlistFields)
	UpdateOnboardingInfo(fields TrackOnboardingInfoFields)
	ChangeEmail(oldEmail, newEmail string)
}

var _ CRM = (*HubSpotEvents)(nil)

// nopCRM is used when no CRM is configured.
type nopCRM struct{}

func (nopCRM) CreateUser(TrackCreateUserFields)                       {}
func (nopCRM) JoinPlacementWaitlist(TrackJoinPlacementWaitlistFields) {}
func (nopCRM) UpdateOnboardingInfo(TrackOnboardingInfoFields)         {}
func (nopCRM) ChangeEmail(string, string)                             {}
