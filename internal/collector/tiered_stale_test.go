// Copyright (c) 2026 Develeap
// SPDX-License-Identifier: MIT

package collector

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	hyperping "github.com/hyperping/hyperping-go"
)

func TestTieredRefresher_ScrapeOKReflectsLatestHotAttempt(t *testing.T) {
	api := &mockAPI{monitors: []hyperping.Monitor{{UUID: "mon_1", Name: "Web", Status: "up"}}}
	tr := newTieredRefresherForTest(api)

	tr.refreshHot(context.Background())
	require.True(t, tr.buildCollectorSnapshot().scrapeOK, "first successful refresh")

	api.monitorsErr = errors.New("api down")
	tr.refreshHot(context.Background())
	snap := tr.buildCollectorSnapshot()
	assert.False(t, snap.scrapeOK, "a failed refresh must surface as scrape_success=0 even though a snapshot is retained")
	assert.Len(t, snap.monitors, 1, "previous snapshot data keeps being served")

	api.monitorsErr = nil
	tr.refreshHot(context.Background())
	assert.True(t, tr.buildCollectorSnapshot().scrapeOK, "recovery restores scrape_success=1")
}

func TestTieredRefresher_ScrapeOKFalseOnHealthcheckFailure(t *testing.T) {
	api := &mockAPI{monitors: []hyperping.Monitor{{UUID: "mon_1", Name: "Web", Status: "up"}}}
	tr := newTieredRefresherForTest(api)
	tr.refreshHot(context.Background())

	api.healthchecksErr = errors.New("hc down")
	tr.refreshHot(context.Background())
	assert.False(t, tr.buildCollectorSnapshot().scrapeOK)
}

func TestTieredRefresher_WarmTotalFailureRetainsSnapshotAndAge(t *testing.T) {
	api := &mockAPI{monitors: []hyperping.Monitor{{UUID: "mon_1", Name: "Web", Status: "up"}}}
	tr := newTieredRefresherForTest(api)
	tr.refreshHot(context.Background())

	prevAt := time.Now().Add(-10 * time.Minute)
	prev := &warmSnapshot{totalAlerts: 5, refreshedAt: prevAt}
	tr.warm.Store(prev)
	tr.warmLastSuccess.Store(prevAt.Unix())

	api.reportsErr = errors.New("reports down")
	api.maintenanceErr = errors.New("maintenance down")
	tr.refreshWarm(context.Background())

	assert.Same(t, prev, tr.warm.Load(), "total warm failure must keep the previous snapshot")
	assert.Equal(t, prevAt.Unix(), tr.warmLastSuccess.Load())
	assert.GreaterOrEqual(t, tr.buildCollectorSnapshot().dataAges["warm"], 590.0,
		"warm data age must keep growing, not reset to 0")
}

func TestTieredRefresher_WarmPartialFailureStillPublishes(t *testing.T) {
	api := &mockAPI{
		monitors:       []hyperping.Monitor{{UUID: "mon_1", Name: "Web", Status: "up"}},
		reportsErr:     errors.New("reports down"),
		maintenanceErr: nil,
	}
	tr := newTieredRefresherForTest(api)
	tr.refreshHot(context.Background())
	tr.refreshWarm(context.Background())
	assert.NotNil(t, tr.warm.Load(), "one surviving fetch is enough to publish")
}

func TestTieredRefresher_OutageListFailureRetainsPreviousOutages(t *testing.T) {
	api := &mockAPI{
		monitors: []hyperping.Monitor{{UUID: "mon_1", Name: "Web", Status: "down"}},
		outages:  []hyperping.Outage{{UUID: "out_1", Monitor: hyperping.MonitorReference{UUID: "mon_1"}}},
	}
	tr := newTieredRefresherForTest(api)
	tr.refreshHot(context.Background())
	require.Len(t, tr.buildCollectorSnapshot().outageIndex, 1)

	api.outagesErr = errors.New("outages down")
	tr.refreshHot(context.Background())
	assert.Len(t, tr.buildCollectorSnapshot().outageIndex, 1,
		"a failed ListOutages must not clear the active outage set")

	api.outagesErr = nil
	api.outages = nil
	tr.refreshHot(context.Background())
	assert.Empty(t, tr.buildCollectorSnapshot().outageIndex, "a successful empty list clears outages")
}
