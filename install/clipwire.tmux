# clipwire — paste a remote clipboard image into the current pane.
#
# Install on the machine where tmux runs (the paste TARGET). prefix + C-v pulls the
# image from the laptop through the SSH reverse tunnel, saves it, and types the file
# path into the focused pane so your CLI agent (e.g. Claude Code) can read it.
# Adjust the key to taste — plain `P` is commonly already bound (e.g. choose-buffer).
#
# PATH covers `setup.sh push` (~/.local/bin), `go install` (~/go/bin) and Homebrew
# (macOS) locations, because tmux run-shell uses a non-login shell that may not have them.
bind-key C-v run-shell 'e=$(mktemp) && if p=$(PATH="$HOME/.local/bin:$HOME/go/bin:/opt/homebrew/bin:$PATH" clipwire pull 2>"$e"); then tmux send-keys -t "#{pane_id}" " $p "; else tmux display-message -c "#{client_name}" -d 5000 -l "$(head -c 300 "$e")"; fi; rm -f "$e"'
