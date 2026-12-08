/*
 * Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package devicewatchlistmanager

import (
	"fmt"
	"log/slog"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
)

// EmptyMetricFileWarnings returns a warning when the metric file defines no
// metrics, for example because it is empty or every line is a comment. The
// configuration stays valid and the exporter starts, but it serves no metrics
// from the file, so the warning makes that visible at startup and in config
// validate and config explain. Other metric sources return no warning.
func EmptyMetricFileWarnings(r *appconfig.Resolved, set *counters.CounterSet) []appconfig.ResolutionWarning {
	source := r.Config.MetricSource
	if source.Kind != appconfig.MetricSourceFile || len(set.DCGMCounters) > 0 || len(set.ExporterCounters) > 0 {
		return nil
	}

	return []appconfig.ResolutionWarning{{
		Message: fmt.Sprintf("%s: the metric file defines no metrics, so the exporter serves none from it", source.File),
		Attrs:   []any{slog.String("file", source.File)},
		Origin:  r.OriginOf("MetricSource"),
	}}
}
