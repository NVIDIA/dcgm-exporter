/*
 * Copyright (c) 2026, NVIDIA CORPORATION. All rights reserved.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *     http://www.apache.org/licenses/LICENSE-2.0
 */

package cmd

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
)

// TestDCGMCheckConfigurationPrecedence proves the new optional settings retain
// flag over environment over file precedence, including an explicit false flag.
func TestDCGMCheckConfigurationPrecedence(t *testing.T) {
	const document = "version: 2\nsources:\n  dcgm:\n    hostengine_unreachable_timeout: 6m\n    detect_mig_changes: {enabled: false, every: 2s}\n"
	for _, tt := range []struct {
		name              string
		env               bool
		args              []string
		timeout, interval time.Duration
		enabled           bool
	}{
		{name: "file", timeout: 6 * time.Minute, interval: 2 * time.Second},
		{name: "environment", env: true, timeout: 7 * time.Minute, interval: 3 * time.Second, enabled: true},
		{name: "flag", env: true, args: []string{"--dcgm-hostengine-unreachable-timeout", "8m", "--mig-change-poll-interval", "4s", "--enable-mig-change-watch=false"}, timeout: 8 * time.Minute, interval: 4 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			unsetFlagEnvVars(t, NewApp().Flags)
			if tt.env {
				t.Setenv("DCGM_EXPORTER_DCGM_HOSTENGINE_UNREACHABLE_TIMEOUT", "7m")
				t.Setenv("DCGM_EXPORTER_MIG_CHANGE_POLL_INTERVAL", "3s")
				t.Setenv("DCGM_EXPORTER_ENABLE_MIG_CHANGE_WATCH", "true")
			}
			resolved, err := resolveFileAt(t, writeConfigFile(t, document), tt.args...)
			require.NoError(t, err)
			assert.Equal(t, tt.timeout, resolved.Config.DCGMHostengineUnreachableTimeout)
			assert.Equal(t, tt.interval, resolved.Config.MIGChangePollInterval)
			assert.Equal(t, tt.enabled, resolved.Config.EnableMIGChangeWatch)
		})
	}
}

// TestDCGMCheckConfigurationRejectsInvalidValues checks each input layer names
// the setting that supplied an invalid polling interval or unreachable timeout.
func TestDCGMCheckConfigurationRejectsInvalidValues(t *testing.T) {
	for _, tt := range []struct {
		name, document, envName, envValue string
		args                              []string
		want                              string
	}{
		{name: "file interval", document: "version: 2\nsources: {dcgm: {detect_mig_changes: {every: 500ms}}}", want: "sources.dcgm.detect_mig_changes.every"},
		{name: "file timeout", document: "version: 2\nsources: {dcgm: {hostengine_unreachable_timeout: 19s}}", want: "sources.dcgm.hostengine_unreachable_timeout"},
		{name: "environment interval", envName: "DCGM_EXPORTER_MIG_CHANGE_POLL_INTERVAL", envValue: "151s", want: "DCGM_EXPORTER_MIG_CHANGE_POLL_INTERVAL"},
		{name: "environment timeout", envName: "DCGM_EXPORTER_DCGM_HOSTENGINE_UNREACHABLE_TIMEOUT", envValue: "1s", want: "DCGM_EXPORTER_DCGM_HOSTENGINE_UNREACHABLE_TIMEOUT"},
		{name: "flag interval", args: []string{"--mig-change-poll-interval", "0s"}, want: "--mig-change-poll-interval"},
		{name: "flag timeout", args: []string{"--dcgm-hostengine-unreachable-timeout", "19s"}, want: "--dcgm-hostengine-unreachable-timeout"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			unsetFlagEnvVars(t, NewApp().Flags)
			if tt.envName != "" {
				t.Setenv(tt.envName, tt.envValue)
			}
			document := tt.document
			if document == "" {
				document = "version: 2\n"
			}
			_, err := resolveFileAt(t, writeConfigFile(t, document), tt.args...)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

// TestDCGMCheckConfigReloadRequiresRestart checks each changed background-check
// setting rejects the candidate, while an unchanged OTLP reread remains usable.
func TestDCGMCheckConfigReloadRequiresRestart(t *testing.T) {
	for _, field := range []string{"unchanged", "unreachable timeout", "poll interval", "MIG detection"} {
		t.Run(field, func(t *testing.T) {
			coord := newTestCoordinator(t)
			coord.reloadConfig.EnableOTLP = true
			coord.reloadConfig.ConfigFile = "exporter.yaml"
			next := coord.reloadConfig.Clone()
			switch field {
			case "unreachable timeout":
				next.DCGMHostengineUnreachableTimeout += time.Minute
			case "poll interval":
				next.MIGChangePollInterval += time.Second
			case "MIG detection":
				next.EnableMIGChangeWatch = !next.EnableMIGChangeWatch
			}
			reads := 0
			coord.readConfig = func() (*appconfig.Config, error) { reads++; return next, nil }

			candidate, err := coord.buildConfigReload()
			assert.Equal(t, 1, reads)
			if field == "unchanged" {
				require.NoError(t, err)
				assert.Same(t, next, candidate)
			} else {
				require.ErrorContains(t, err, "changing sources.dcgm background check settings requires exporter restart")
				assert.Nil(t, candidate)
			}
		})
	}
}
