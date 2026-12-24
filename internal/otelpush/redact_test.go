// Copyright (c) 2026 Develeap
// SPDX-License-Identifier: MIT

package otelpush

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRedactEndpoint(t *testing.T) {
	for in, want := range map[string]string{ //nolint:gosec // G101: test fixtures, not real credentials
		"https://user:s3cret@otel.example.com:4318/base": "https://otel.example.com:4318/base",
		"https://token@otel.example.com":                 "https://otel.example.com",
		"localhost:4317":                                 "localhost:4317",
		"https://otel.example.com/v1":                    "https://otel.example.com/v1",
		"http://u:p@host:bad/x":                          "http://host:bad/x",
		"u:s3cret@host:4317":                             "host:4317",
	} {
		assert.Equal(t, want, RedactEndpoint(in), in)
	}
}

// An invalid URL-form endpoint must not put its userinfo in the error: the
// url.Parse error text carries the whole input.
func TestNewPusher_InvalidEndpointErrorHasNoUserinfo(t *testing.T) {
	cfg := Config{Endpoint: "http://user:s3cret@host:bad%zz/x", Protocol: "http", Interval: 60e9}
	_, err := newPusher(context.Background(), cfg, fixtureSource())
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "s3cret")
	assert.NotContains(t, err.Error(), "user:")
}
