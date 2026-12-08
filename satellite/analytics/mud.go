// Copyright (C) 2025 Storj Labs, Inc.
// See LICENSE for copying information.

package analytics

import (
	"storj.io/storj/shared/modular/config"
	"storj.io/storj/shared/mud"
)

// Module is a mud module.
func Module(ball *mud.Ball) {
	config.RegisterConfig[Config](ball, "analytics")
	mud.RegisterInterfaceImplementation[FreezeTracker, *Service](ball)
	// HubSpot is the default CRM. --components=!analytics.CRM disables it,
	// --components=analytics.CRM=<impl> replaces it.
	mud.RegisterInterfaceImplementation[CRM, *HubSpotEvents](ball)
}
