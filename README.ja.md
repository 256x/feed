# LiteralFeed

[English](README.md) | 日本語

自分のマシンで動く小さな RSS/Atom リーダー。Go のバイナリ 1 つ、標準ライブラリのみ。
アカウントもデータベースも常駐プロセスもなし。

自分の環境向けに作ったもの。使える人はどうぞ。

- 2 ペイン: 左にサイト別の未読一覧、右に記事そのもの
- サイトの URL を入れるだけで追加。フィードは自動で探す
- クリックで既読。一括既読もできる
- 巻き戻し: 日付を入れると、それ以降の記事が未読に戻る
- キー操作: `j` / `k` で次と前、`o` で新しいタブ
- ページを開くと起動し、15 分操作がなければ終了(systemd ソケット起動)

Linux 専用。

## インストール(Linux)

    git clone https://github.com/256x/literalfeed
    cd literalfeed
    go build -o ~/.local/bin/literalfeed .
    mkdir -p ~/.config/systemd/user
    cp systemd/literalfeed.* ~/.config/systemd/user/
    systemctl --user enable --now literalfeed.socket

あとは <http://127.0.0.1:8765> をブックマークする。

systemd がない場合は `literalfeed serve`、または `literalfeed`(取得してブラウザを開く)。

ビルドし直したら `systemctl --user stop literalfeed.service` で古いサーバーを止める。

## コマンド

操作はすべてブラウザでできる。コマンドも使える。

    literalfeed add URL | rm URL|N | ls | opml FILE | read | term | html | show

`opml FILE` で他のリーダーから書き出した購読一覧を取り込める。

## データ

購読と記事は `~/.local/share/literalfeed/state.json` に保存する。

## 記事の表示について

埋め込みを拒否するサイトが多いため、ローカルサーバーが記事を取得して右ペインに渡す。
対象は購読中のサイトと同じホストのみ。この経路ではローカル/プライベートアドレスに接続せず、
ページは sandbox 内で動く。`Host` や `Origin` が外部のリクエストは拒否する。
ログインが必要なページや、スクリプトに強く依存するページは崩れることがある。
その場合は右上のリンクで元ページを開く。

動かしているマシン専用。ネットワークに公開しないこと。

## ライセンス

MIT
