#!/bin/bash

# Required parameters:
# @raycast.schemaVersion 1
# @raycast.title HRun Launch
# @raycast.mode silent

# Optional parameters:
# @raycast.icon 🚀
# @raycast.argument1 { "type": "text", "placeholder": "slug or slug@host (empty = open Web UI)", "optional": true }
# @raycast.argument2 { "type": "text", "placeholder": "harness override (optional, e.g. claude)", "optional": true }
# @raycast.packageName HRun

# Documentation:
# @raycast.description Launch any local or SSH AI coding project via HRun straight into your configured terminal.
# @raycast.author ice5kysl
# @raycast.authorURL https://github.com/ice5kysl/hrun

export PATH="$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin:$PATH"

TARGET="${1:-}"
HARNESS="${2:-}"

if ! command -v hrun >/dev/null 2>&1; then
  echo "hrun not found in PATH (~/.local/bin or /opt/homebrew/bin)"
  exit 1
fi

if [ -z "$TARGET" ]; then
  nohup hrun web >/dev/null 2>&1 &
  echo "Opened HRun Web workspace"
  exit 0
fi

# Launch project via HRun CLI in Ghostty / configured terminal
HRUN_BIN="$(command -v hrun)"
CMD="'$HRUN_BIN'"
if [ -n "$HARNESS" ]; then
  CMD="$CMD -a '$HARNESS'"
fi
CMD="$CMD '$TARGET'"

if [ -d "/Applications/Ghostty.app" ] || [ -d "$HOME/Applications/Ghostty.app" ]; then
  osascript <<EOF
tell application "Ghostty"
  activate
  if (count of windows) > 0 then
    set newTab to new tab in front window
    set t to focused terminal of newTab
  else
    set newWin to new window
    set t to focused terminal of selected tab of newWin
  end if
  input text "$CMD" to t
  send key "enter" to t
end tell
EOF
elif [ -d "/Applications/iTerm.app" ]; then
  osascript -e "tell application \"iTerm\" to activate" -e "tell application \"iTerm\" to tell current window to create tab with default profile command \"$CMD\""
else
  osascript -e "tell application \"Terminal\" to activate" -e "tell application \"Terminal\" to do script \"$CMD\""
fi

echo "Launched $TARGET"
