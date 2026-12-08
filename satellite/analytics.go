// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package satellite

import (
	"go.uber.org/zap"

	"storj.io/storj/private/lifecycle"
	"storj.io/storj/satellite/analytics"
)

// newAnalyticsService creates the analytics service for the legacy peers.
// HubSpot is started only when analytics is enabled.
func newAnalyticsService(log *zap.Logger, config *Config, services *lifecycle.Group) *analytics.Service {
	var crm analytics.CRM
	if config.Analytics.Enabled {
		hubspot := analytics.NewHubSpotEvents(log.Named("analytics:hubspotclient"), config.Analytics.HubSpot, config.Console.SatelliteName)
		services.Add(lifecycle.Item{Name: "analytics:hubspot", Run: hubspot.Run})
		crm = hubspot
	}

	service := analytics.NewService(log.Named("analytics:service"), config.Analytics, config.Console.SatelliteName, config.Console.ExternalAddress, crm)
	services.Add(lifecycle.Item{Name: "analytics:service", Close: service.Close})
	return service
}
