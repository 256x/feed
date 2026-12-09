# feed

Minimal local RSS/Atom reader. Single Go binary, standard library only.

- Subscriptions and items are stored in `~/.local/share/feed/state.json`.
- `feed serve` runs a local web UI on `127.0.0.1:8765`: folded per-site list on the left, article on the right.
  Articles are proxied (embedding blockers stripped, sandboxed) and only for hosts of subscribed items.
- Refresh, mark-all-read, add (site URL or feed URL, autodiscovery) and unsubscribe are all done in the UI.
- Items are marked read when clicked. Enter a date (yyyymmdd) to mark everything since then unread again.

## Build / install

    go build -o ~/.local/bin/feed .

## Socket activation (no resident process)

    cp systemd/feed.* ~/.config/systemd/user/
    systemctl --user enable --now feed.socket

The server exits after 15 minutes without requests; the socket starts it again on the next visit.
Stop it before testing a new build: `systemctl --user stop feed.service`.

## CLI

    feed add URL | rm URL|N | ls | opml FILE | read | term | html | show
