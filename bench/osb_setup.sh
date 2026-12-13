#!/bin/sh
# Create bench/.venv-osb with opensearch-benchmark. Needs uv or python3.11.
set -e
cd "$(dirname "$0")"
if [ ! -x .venv-osb/bin/python ]; then
  if command -v uv >/dev/null; then uv venv -q -p 3.11 .venv-osb
  else python3.11 -m venv .venv-osb; fi
fi
if command -v uv >/dev/null; then uv pip install -q -p .venv-osb/bin/python -r requirements-osb.txt
else .venv-osb/bin/pip install -q -r requirements-osb.txt; fi
.venv-osb/bin/opensearch-benchmark --version
