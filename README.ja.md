# Literal Feed

[English](README.md) | 日本語

自分のマシンで動く小さな RSS/Atom リーダー。Go のバイナリ 1 つ、標準ライブラリのみ。
アカウントもデータベースも常駐プロセスもなし。

自分の環境向けに作ったもの。使える人はどうぞ。

- 2 ペイン: 左にサイト別の未読一覧、右に記事そのもの
- サイトの URL を入れるだけで追加。フィードは自動で探す
- クリックで既読。一括既読もできる
- 未読のないサイトは薄く表示し、名前を押すとサイトを開く
- 巻き戻し: 日付を入れると、それ以降の記事が未読に戻る
- OPML の取り込みと書き出し(左ペインのボタン)。他のリーダーとの行き来に使える
- 右ペインではサイトのスクリプトを止める。必要なページは **JS** ボタンで実行
- キー操作: `j` / `k` で次と前、`o` で新しいタブ
- ページを開くと起動し、15 分操作がなければ終了(systemd ソケット起動)

Linux 専用。

## インストール(Linux)

    git clone https://github.com/256x/feed
    cd feed
    go build -o ~/.local/bin/literalfeed .
    mkdir -p ~/.config/systemd/user
    cp systemd/literalfeed.* ~/.config/systemd/user/
    systemctl --user enable --now literalfeed.socket

あとは <http://127.0.0.1:8765> をブックマークする。

systemd がない場合は `literalfeed serve`、または `literalfeed`(取得してブラウザを開く)。

ビルドし直したら `systemctl --user stop literalfeed.service` で古いサーバーを止める。

## コマンド

操作はすべてブラウザでできる。コマンドも使える。

    literalfeed add URL | rm URL|N | ls | opml FILE | export [FILE] | read | term | html | show

`opml FILE` で他のリーダーから書き出した購読一覧を取り込める。`export [FILE]` で自分の購読を OPML に書き出す(FILE を省くと標準出力)。`state.json` で `"private": true` を付けたフィードは書き出しに含めない。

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
