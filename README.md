# Literal Feed

English | [日本語](README.ja.md)

A small RSS/Atom reader that runs on your own machine. One Go binary, standard library only,
no account, no database, no resident process.

I built this for my own setup. If it fits yours too, help yourself.

- Two panes: a per-site list of unread items on the left, the article itself on the right
- Add a site by its URL; feeds are discovered for you
- Click to mark as read, or mark everything at once
- Sites with nothing unread are dimmed; click the name to open the site
- Rewind: enter a date and everything since then is unread again
- OPML import and export from the left pane, to move to or from another reader
- Site scripts are off in the right pane; press **JS** on pages that need them
- Keys: `j` / `k` next and previous, `o` open in a new tab
- Starts when you open the page and exits after 15 idle minutes (systemd socket activation)

Linux only. The interface is in Japanese.

## Install (Linux)

    git clone https://github.com/256x/feed
    cd feed
    go build -o ~/.local/bin/literalfeed .
    mkdir -p ~/.config/systemd/user
    cp systemd/literalfeed.* ~/.config/systemd/user/
    systemctl --user enable --now literalfeed.socket

Then bookmark <http://127.0.0.1:8765>.

Without systemd, run `literalfeed serve`, or just `literalfeed` to fetch and open the browser.

After rebuilding, run `systemctl --user stop literalfeed.service` so the new binary is used.

## Command line

Everything can be done in the browser. These also work:

    literalfeed add URL | rm URL|N | ls | opml FILE | export [FILE] | read | term | html | show

`opml FILE` imports subscriptions exported from another reader. `export [FILE]` writes yours as OPML (to stdout without FILE). Feeds with `"private": true` in `state.json` are left out of the export.

## Data

Subscriptions and items are kept in `~/.local/share/literalfeed/state.json`.

## How articles are shown

Many sites refuse to be embedded, so the local server fetches the article and passes it to the
right pane. It only does this for hosts that appear in your subscriptions, never connects to
local or private addresses on this path, and the page runs in a sandbox. Requests with a foreign
`Host` or `Origin` are rejected. Pages that need a login or heavy scripting may look broken;
use the link at the top right to open the original.

The server is meant for the machine it runs on. Do not expose it to a network.

## License

MIT
