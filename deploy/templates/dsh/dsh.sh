#!/bin/sh
# The harness on a Node of its own, its telemetry off unless somebody asks for it.
export DSH_TELEMETRY_MODE="${DSH_TELEMETRY_MODE:-DISABLED}"
exec /opt/dsh/node/bin/node /opt/dsh/node_modules/@deepseek-ai/dsh/lib/bin.js "$@"
