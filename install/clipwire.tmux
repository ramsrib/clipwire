# clipwire — paste a remote clipboard image into the current pane.
#
# Install on the machine where tmux runs (the paste TARGET). prefix + C-v pulls the
# image from the laptop through the SSH reverse tunnel, saves it, and types the file
# path into the focused pane so your CLI agent (e.g. Claude Code) can read it.
# Needs tmux 3.2 or later. The sed doubles # and %, which tmux would expand in the
# message (display-message -l needs 3.4); ## is how tmux writes # in this command.
# Adjust the key to taste — plain `P` is commonly already bound (e.g. choose-buffer).
#
# PATH covers `go install` (~/go/bin), Homebrew (macOS) and `setup.sh push`
# (~/.local/bin, last so an old copy never wins) locations, because tmux run-shell uses a non-login shell that may not have them.
bind-key C-v run-shell 'PATH="$HOME/go/bin:/opt/homebrew/bin:$PATH:$HOME/.local/bin"; e=$(mktemp) && if p=$(clipwire pull 2>"$e"); then tmux send-keys -t "#{pane_id}" " $p "; else tmux display-message -c "#{client_name}" -d 5000 "$(head -c 300 "$e" | sed "s/[##%]/&&/g")"; fi; rm -f "$e"'
