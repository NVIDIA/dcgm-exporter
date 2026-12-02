/*
 * Copyright (c) 2026, NVIDIA CORPORATION. All rights reserved.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 * http://www.apache.org/licenses/LICENSE-2.0
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package cmd

import (
	"fmt"

	"github.com/urfave/cli/v2"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/configinspect"
)

// catalogCommand registers compiled lookups without resolving exporter configuration.
func catalogCommand() *cli.Command {
	group := &cli.Command{
		Name: commandCatalog, Usage: "List known signals and their output mappings",
		HideHelpCommand: true, OnUsageError: inspectionOnUsageError, Before: rememberInspectionDelimiter,
	}
	group.Action = func(c *cli.Context) error {
		if c.NArg() != 0 {
			return usageError(fmt.Errorf("unknown catalog command; expected list or show"))
		}

		return writeCommandHelp(c, c.Command)
	}

	for _, name := range []string{"list", "show"} {
		args := "[--output text|json] [--verbose]"
		usage := "List known signals and their output mappings"
		if name == "show" {
			args = "KEY " + args
			usage = "Show a signal by signal ID, DCGM field name or OTLP name"
		}
		group.Subcommands = append(group.Subcommands, &cli.Command{
			Name: name, Usage: usage, ArgsUsage: args, HideHelpCommand: true,
			Flags: inspectionFlags(commandCatalog), Action: withInspectionSignals(runCatalogInspection), OnUsageError: inspectionOnUsageError,
		})
	}

	return group
}

// runCatalogInspection validates operands and writes catalog results or plain diagnostics.
func runCatalogInspection(c *cli.Context) error {
	if err := c.Err(); err != nil {
		return err
	}

	key := c.Args().First()
	if c.NArg() > 0 && (key == "" || key == "-") {
		return usageError(fmt.Errorf("invalid catalog key; see catalog --help"))
	}

	beforeKey, _ := c.App.Metadata[inspectionDelimiterMetadataKey].(bool)
	if beforeKey && c.NArg() > 1 {
		return usageError(fmt.Errorf("extra operands after --; see catalog --help"))
	}

	options, err := inspectionOperands(c)
	if err != nil {
		return usageError(err)
	}

	if len(options.tail) != 0 {
		return usageError(fmt.Errorf("extra operands after --; see catalog --help"))
	}

	if c.Command.Name == "show" && options.path == "" {
		return usageError(fmt.Errorf("catalog show requires exactly one key"))
	}

	if c.Command.Name == "list" && options.path != "" {
		return usageError(fmt.Errorf("extra operands; catalog list accepts no key"))
	}

	result, err := configinspect.Catalog(c.Context, c.Command.Name, options.path, configinspect.OutputFormat(options.output), options.verbose)
	if err != nil {
		return writeResult(c, configinspect.Result{
			Stderr: []byte("error: " + configinspect.EscapeText(err.Error()) + "\n"), Failure: err,
		})
	}

	return writeResult(c, result)
}
