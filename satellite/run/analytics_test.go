// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package root

import (
	"slices"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"storj.io/common/cfgstruct"
	"storj.io/common/testcontext"
	"storj.io/storj/satellite/analytics"
	"storj.io/storj/shared/modular"
	"storj.io/storj/shared/modular/cli"
	"storj.io/storj/shared/modular/config"
	"storj.io/storj/shared/mud"
)

// The analytics service must work without the CRM.
func TestHubSpotIsOptional(t *testing.T) {
	newBall := func() *mud.Ball {
		ball := mud.NewBall()
		mud.Provide[*modular.StopTrigger](ball, func() *modular.StopTrigger {
			return &modular.StopTrigger{}
		})
		mud.Provide[*cli.ConfigDir](ball, func() *cli.ConfigDir {
			return &cli.ConfigDir{Dir: t.TempDir()}
		})
		mud.View[*cli.ConfigDir, cli.ConfigDir](ball, mud.Dereference)
		Module(ball)
		return ball
	}
	isHubSpot := mud.SelectIfExists[*analytics.HubSpotEvents]()
	isService := mud.SelectIfExists[*analytics.Service]()

	t.Run("enabled by default", func(t *testing.T) {
		ball := newBall()
		selected := mud.FindSelectedWithDependencies(ball, (&Core{}).GetSelector(ball))
		require.True(t, slices.ContainsFunc(selected, isService))
		require.True(t, slices.ContainsFunc(selected, isHubSpot))
	})

	t.Run("disabled", func(t *testing.T) {
		ctx := testcontext.New(t)
		ball := newBall()

		// same as cli.MudCommand.Setup does with --components
		cs := modular.ParseComponentSelection(ball, "!analytics.CRM")
		selector := mud.And(mud.Or((&Core{}).GetSelector(ball), cs.Selector), mud.Not(cs.Exclusion))

		selected := mud.FindSelectedWithDependencies(ball, selector)
		require.True(t, slices.ContainsFunc(selected, isService))
		require.False(t, slices.ContainsFunc(selected, isHubSpot))

		service := mud.Select[*analytics.Service](ball)
		require.NoError(t, config.BindAll(ctx, &cobra.Command{}, ball, service, cfgstruct.UseTestDefaults()))
		require.NoError(t, mud.ForEachDependency(ball, service, mud.Initialize(ctx), mud.All))
		require.NotNil(t, mud.MustLookup[*analytics.Service](ball))
		require.Nil(t, mud.MustLookupComponent[*analytics.HubSpotEvents](ball).Instance(), "hubspot must not be created")
	})
}
