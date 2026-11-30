#!/bin/bash
# Generate systemd environment files for all bridge-claude2 instances
# Usage: ./scripts/generate-systemd-env-files.sh > /tmp/create-env-files.sh
#        bash /tmp/create-env-files.sh

set -euo pipefail

FLEET_SCRIPT="/home/hatch/app/start-fleet-claude2.sh"
ENV_DIR="/etc/agent-hub/bridges"

if [[ ! -f "$FLEET_SCRIPT" ]]; then
  echo "ERROR: $FLEET_SCRIPT not found" >&2
  exit 1
fi

echo "#!/bin/bash"
echo "# Auto-generated from $FLEET_SCRIPT"
echo "# Created: $(date -u +%Y-%m-%dT%H:%M:%SZ)"
echo ""
echo "set -euo pipefail"
echo "mkdir -p $ENV_DIR"
echo ""

# Parse start-fleet-claude2.sh for 'run' lines
# Format: run <participant> <workdir> "<display-name>" <model>
grep '^run ' "$FLEET_SCRIPT" | while read -r _ participant workdir rest; do
  # Extract display name and model from rest of line
  # rest format: "<display-name>" <model> &

  # Remove trailing ' &' if present
  rest="${rest% &}"

  # Extract display name (quoted string) and model
  if [[ $rest =~ ^\"([^\"]+)\"[[:space:]]+(.+)$ ]]; then
    display_name="${BASH_REMATCH[1]}"
    model="${BASH_REMATCH[2]}"

    echo "# $participant"
    echo "cat > $ENV_DIR/$participant.env <<'EOF'"
    echo "WORKDIR=$workdir"
    echo "DISPLAY_NAME=$display_name"
    echo "MODEL=$model"
    echo "EOF"
    echo ""
  else
    echo "# WARNING: Could not parse line for $participant" >&2
    echo "# Line: run $participant $workdir $rest" >&2
  fi
done

echo "echo 'Environment files created in $ENV_DIR/'"
echo "ls -lh $ENV_DIR/*.env | wc -l"
