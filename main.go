// literalfeed: minimal local RSS/Atom reader. Stores state in JSON, prints unread links.
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type Feed struct {
	URL   string `json:"url"`
	Title string `json:"title"`
	Site  string `json:"site,omitempty"` // サイトのトップ(フィードのchannel/alternateリンク)
	// Private: OPML書き出しに含めない(state.jsonを手で編集して指定)
	Private bool `json:"private,omitempty"`
}

type Item struct {
	Feed  string    `json:"feed"`
	Title string    `json:"title"`
	Link  string    `json:"link"`
	Date  time.Time `json:"date"`
	Seen  time.Time `json:"seen"` // first fetched
	Read  bool      `json:"read"`
	Shown bool      `json:"shown"` // rendered in last page; becomes read at next check
}

type State struct {
	Feeds []Feed          `json:"feeds"`
	Items map[string]Item `json:"items"` // key: link
}

var statePath string

func load() *State {
	s := &State{Items: map[string]Item{}}
	if b, err := os.ReadFile(statePath); err == nil {
		json.Unmarshal(b, s)
	}
	if s.Items == nil {
		s.Items = map[string]Item{}
	}
	return s
}

func (s *State) save() {
	b, _ := json.MarshalIndent(s, "", " ")
	tmp := statePath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		die(err)
	}
	if err := os.Rename(tmp, statePath); err != nil {
		die(err)
	}
}

func die(err error) { fmt.Fprintln(os.Stderr, "error:", err); os.Exit(1) }

// ---- parsing (RSS 2.0 / RDF / Atom) ----

type xmlLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
	Text string `xml:",chardata"`
}

type xmlEntry struct {
	Title     string    `xml:"title"`
	Links     []xmlLink `xml:"link"`
	GUID      string    `xml:"guid"`
	PubDate   string    `xml:"pubDate"`
	DCDate    string    `xml:"date"`
	Published string    `xml:"published"`
	Updated   string    `xml:"updated"`
}

type xmlDoc struct {
	XMLName xml.Name
	Title   string     `xml:"channel>title"`
	ATitle  string     `xml:"title"`
	Items   []xmlEntry `xml:"channel>item"`
	RDF     []xmlEntry `xml:"item"`
	Entries []xmlEntry `xml:"entry"`
	ChLinks []xmlLink  `xml:"channel>link"` // RSS/RDF: サイトURL(atom:linkも混ざるのでentryLinkで選ぶ)
	Links   []xmlLink  `xml:"link"`         // Atom: feed直下のlink
}

var layouts = []string{time.RFC1123Z, time.RFC1123, time.RFC3339, "Mon, 2 Jan 2006 15:04:05 -0700", "Mon, 2 Jan 2006 15:04:05 MST", "2006-01-02T15:04:05"}

func parseDate(ss ...string) time.Time {
	for _, s := range ss {
		s = strings.TrimSpace(s)
		for _, l := range layouts {
			if t, err := time.Parse(l, s); err == nil {
				return t
			}
		}
	}
	return time.Time{}
}

func entryLink(e xmlEntry) string {
	for _, l := range e.Links {
		if l.Href != "" && (l.Rel == "" || l.Rel == "alternate") {
			return l.Href
		}
	}
	for _, l := range e.Links {
		if t := strings.TrimSpace(l.Text); t != "" {
			return t
		}
	}
	if strings.HasPrefix(e.GUID, "http") {
		return e.GUID
	}
	return ""
}

// siteURL: フィードのリンクからサイトのURLを選ぶ。相対は絶対化し、http(s)以外は捨てる
func siteURL(feedURL string, links []xmlLink) string {
	l := entryLink(xmlEntry{Links: links})
	base, err := url.Parse(feedURL)
	if err != nil || l == "" {
		return ""
	}
	u, err := base.Parse(l)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	return u.String()
}

var client = &http.Client{Timeout: 20 * time.Second}

func fetch(url string) (string, []Item, string, error) {
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("User-Agent", "literalfeed/0.1")
	resp, err := client.Do(req)
	if err != nil {
		return "", nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", nil, "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 20<<20))
	if err != nil {
		return "", nil, "", err
	}
	var d xmlDoc
	dec := xml.NewDecoder(strings.NewReader(string(body)))
	dec.Strict = false
	dec.CharsetReader = func(cs string, r io.Reader) (io.Reader, error) { return r, nil }
	if err := dec.Decode(&d); err != nil {
		return "", nil, "", err
	}
	switch strings.ToLower(d.XMLName.Local) {
	case "rss", "feed", "rdf":
	default:
		return "", nil, "", fmt.Errorf("フィードではない")
	}
	entries := append(append(d.Items, d.RDF...), d.Entries...)
	title := strings.TrimSpace(d.Title)
	if title == "" {
		title = strings.TrimSpace(d.ATitle)
	}
	var items []Item
	for _, e := range entries {
		link := entryLink(e)
		if link == "" {
			continue
		}
		items = append(items, Item{
			Feed:  url,
			Title: strings.Join(strings.Fields(e.Title), " "),
			Link:  link,
			Date:  parseDate(e.PubDate, e.DCDate, e.Published, e.Updated),
		})
	}
	return title, items, siteURL(url, append(d.ChLinks, d.Links...)), nil
}

// ---- commands ----

func link(url, text string) string { // OSC 8 clickable link
	return "\x1b]8;;" + url + "\x1b\\" + text + "\x1b]8;;\x1b\\"
}

func check(s *State) {
	type res struct {
		i     int
		title string
		site  string
		items []Item
		err   error
	}
	ch := make(chan res)
	var wg sync.WaitGroup
	sem := make(chan struct{}, 16)
	for i, f := range s.Feeds {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			t, it, site, err := fetch(f.URL)
			ch <- res{i, t, site, it, err}
		}()
	}
	go func() { wg.Wait(); close(ch) }()
	now := time.Now()
	hasItems := map[string]bool{}
	for _, it := range s.Items {
		hasItems[it.Feed] = true
	}
	added := 0
	listed := map[string]bool{}
	for r := range ch {
		f := &s.Feeds[r.i]
		if r.err != nil {
			fmt.Fprintf(os.Stderr, "! %s: %v\n", f.URL, r.err)
			continue
		}
		if r.title != "" {
			f.Title = r.title
		}
		if r.site != "" {
			f.Site = r.site
		}
		known := hasItems[f.URL]
		for _, it := range r.items {
			listed[it.Link] = true
			if _, ok := s.Items[it.Link]; ok {
				continue
			}
			it.Seen = now
			it.Read = !known // newly subscribed feed: existing backlog starts as read
			s.Items[it.Link] = it
			added++
		}
	}
	// prune read items older than 90 days that the feed no longer lists
	for k, it := range s.Items {
		if it.Read && !listed[k] && now.Sub(it.Seen) > 90*24*time.Hour {
			delete(s.Items, k)
		}
	}
	s.save()
}

func show(s *State) {
	titles := map[string]string{}
	for _, f := range s.Feeds {
		titles[f.URL] = f.Title
	}
	by := map[string][]Item{}
	for _, it := range s.Items {
		if !it.Read {
			by[it.Feed] = append(by[it.Feed], it)
		}
	}
	n := 0
	for _, f := range s.Feeds {
		its := by[f.URL]
		if len(its) == 0 {
			continue
		}
		sort.Slice(its, func(i, j int) bool { return its[i].Date.After(its[j].Date) })
		name := f.Title
		if name == "" {
			name = f.URL
		}
		fmt.Printf("\n\x1b[1;36m%s\x1b[0m\n", name)
		for _, it := range its {
			t := it.Title
			if t == "" {
				t = it.Link
			}
			d := ""
			if !it.Date.IsZero() {
				d = it.Date.Local().Format("01/02 ")
			}
			fmt.Printf("  \x1b[2m%s\x1b[0m%s\n", d, link(it.Link, t))
			n++
		}
	}
	if n == 0 {
		fmt.Println("新着なし")
	}
}

var page = template.Must(template.New("p").Parse(`<!doctype html><html lang="ja"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Literal Feed</title>
<link rel="icon" href="data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 32 32'%3E%3Crect width='32' height='32' rx='7' fill='%23f28c28'/%3E%3Ccircle cx='9' cy='23' r='3' fill='%23fff'/%3E%3Cpath d='M6 13a13 13 0 0 1 13 13M6 6a20 20 0 0 1 20 20' fill='none' stroke='%23fff' stroke-width='3' stroke-linecap='round'/%3E%3C/svg%3E">
<style>
:root{color-scheme:light dark;--b:#8885}
*{box-sizing:border-box}
body{margin:0;font:15px/1.5 system-ui,"Noto Sans CJK JP",sans-serif;height:100vh;display:flex}
#l{width:24rem;max-width:45vw;overflow-y:auto;border-right:1px solid var(--b);padding:0 .8rem 2rem;flex:none}
#top{position:sticky;top:0;background:Canvas;padding:.6rem 0;display:flex;gap:.6rem;align-items:center;border-bottom:1px solid var(--b);z-index:1}
#top span{opacity:.6;font-size:.85rem;flex:1}
#menu{border-bottom:1px solid var(--b);padding-bottom:.2rem}
button{font:inherit;padding:.2rem .8rem;cursor:pointer}
summary{font-size:.85rem;font-weight:600;padding:.45rem .2rem;cursor:pointer;display:flex;gap:.5rem;border-bottom:1px solid var(--b);list-style-position:inside}
summary small{margin-left:auto;opacity:.5;font-weight:normal}
.z>summary{opacity:.4;font-weight:normal}
.z>summary:hover{opacity:.9}
.z a.site{color:inherit;text-decoration:none}.z a.site:hover{text-decoration:underline}
.del{border:0;background:none;opacity:.3;padding:0 .3rem;cursor:pointer;font-size:.8rem}.del:hover{opacity:1;color:#e55}
ul{list-style:none;padding:0;margin:0}
li a{display:block;padding:.3rem .4rem;text-decoration:none;border-radius:4px;color:inherit}
li a:hover{background:#8882}li a.on{background:#4a90e255}li a.v{opacity:.5}
time{font-size:.75rem;opacity:.5;margin-right:.5rem;font-variant-numeric:tabular-nums}
#r{flex:1;display:flex;flex-direction:column;min-width:0}
#bar{padding:.4rem .8rem;border-bottom:1px solid var(--b);font-size:.85rem;display:flex;gap:1rem}
#js{font-size:.8rem;padding:0 .5rem}#js[aria-pressed="true"]{background:#4a90e255}
#bar b{flex:1;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;font-weight:normal}
iframe{flex:1;border:0;background:#fff}
.noserve #r{display:none}.noserve #l{width:auto;max-width:46rem;margin:auto;border:0}
</style>
<body class="{{if not .Serve}}noserve{{end}}">
<div id="l"><div id="top">{{if .Serve}}<button type="button" id="mb" aria-label="メニュー" aria-expanded="false">☰</button>{{end}}<span>{{.Total}}件 · {{.At}}</span>{{if .Serve}}<form method="post" action="/refresh" style="margin:0"><button>更新</button></form>{{end}}</div>
{{if .Serve}}<div id="menu" hidden>
<form id="af" style="display:flex;gap:.4rem;margin:.6rem 0"><input name="url" placeholder="サイトorフィードURLを追加" required style="flex:1;min-width:0;font:inherit;padding:.2rem .4rem"><button>追加</button></form>
<form method="post" action="/rewind" style="display:flex;gap:.4rem;margin:.6rem 0"><input name="date" placeholder="yyyymmdd" required pattern="[0-9]{8}" maxlength="8" inputmode="numeric" style="flex:1;min-width:0;font:inherit;padding:.2rem .4rem"><button>巻き戻し</button></form>
<div style="display:flex;gap:.4rem;flex-wrap:wrap;margin:.6rem 0"><form method="post" action="/read" style="margin:0"><input type="hidden" name="all" value="1"><button>全部既読</button></form><button type="button" id="oi">OPML取込</button><button type="button" id="ox">OPML書き出し</button><input type="file" id="of" accept=".opml,.xml,text/xml,application/xml" hidden></div>
</div>{{end}}
{{range .Groups}}<details{{if not .Items}} class="z"{{end}}><summary>{{if .Items}}{{.Name}}{{else}}<a class="site" href="{{.Site}}" target="_blank" rel="noopener noreferrer" title="サイトを開く">{{.Name}}</a>{{end}}<small>{{len .Items}}</small>{{if $.Serve}}<button class="del" data-u="{{.URL}}" title="購読解除">✕</button>{{end}}</summary><ul>{{range .Items}}<li><a href="{{.Link}}" data-v="{{.View}}" target="_blank" rel="noopener noreferrer"><time>{{.D}}</time>{{.Title}}</a></li>{{end}}</ul></details>
{{else}}<p style="opacity:.6">購読なし</p>{{end}}</div>
{{if .Serve}}<div id="r"><div id="bar"><b id="bt">j/k で移動</b><button type="button" id="js" aria-pressed="false" title="このページのスクリプトを実行して読み直す">JS</button><a id="bo" href="#" target="_blank" rel="noopener noreferrer">元ページ↗</a></div>
<iframe id="f" sandbox="allow-scripts allow-popups allow-popups-to-escape-sandbox allow-forms" referrerpolicy="no-referrer"></iframe></div>
<script>
const A=[...document.querySelectorAll("#l li a")];let cur=-1;
let js=false;const jb=document.getElementById("js");
function load(){if(cur<0)return;jb.setAttribute("aria-pressed",js);document.getElementById("f").src=A[cur].dataset.v+(js?"&js=1":"")}
jb.addEventListener("click",()=>{if(cur<0)return;js=!js;load()});
function go(i){if(i<0||i>=A.length)return;cur=i;A.forEach(a=>a.classList.remove("on"));const a=A[i];a.classList.add("on","v");a.closest("details").open=true;a.scrollIntoView({block:"nearest"});
if(!a.dataset.r){a.dataset.r=1;fetch("/read",{method:"POST",body:new URLSearchParams({u:a.href})})}js=false;load();{const t=a.querySelector("time").textContent;document.getElementById("bt").textContent=t+" | "+a.textContent.slice(t.length)};document.getElementById("bo").href=a.href}
A.forEach((a,i)=>a.addEventListener("click",e=>{if(e.ctrlKey||e.metaKey||e.shiftKey||e.button)return;e.preventDefault();go(i)}));
document.querySelectorAll(".del").forEach(b=>b.addEventListener("click",async e=>{e.preventDefault();e.stopPropagation();const n=b.parentElement.firstChild.textContent;if(!confirm("購読解除: "+n+"?"))return;await fetch("/rm",{method:"POST",body:new URLSearchParams({url:b.dataset.u})});location.reload()}));
const mb=document.getElementById("mb"),mn=document.getElementById("menu");
function tg(v){mn.hidden=!v;mb.setAttribute("aria-expanded",v)}
mb.addEventListener("click",()=>tg(mn.hidden));
addEventListener("keydown",e=>{if(e.key=="Escape")tg(false)});
document.getElementById("ox").addEventListener("click",()=>{location.href="/export.opml"});
document.getElementById("oi").addEventListener("click",()=>document.getElementById("of").click());
document.getElementById("of").addEventListener("change",async e=>{const fi=e.target,fl=fi.files[0];if(!fl)return;const b=document.getElementById("oi");b.disabled=true;b.textContent="…";const fd=new FormData();fd.append("file",fl);const r=await fetch("/import",{method:"POST",body:fd});const t=await r.text();fi.value="";alert(t);if(r.ok)location.reload();else{b.disabled=false;b.textContent="OPML取込"}});
document.getElementById("af").addEventListener("submit",async e=>{e.preventDefault();const f=e.target,b=f.querySelector("button");b.disabled=true;b.textContent="…";const r=await fetch("/add",{method:"POST",body:new URLSearchParams(new FormData(f))});if(r.ok)location.reload();else{alert(await r.text());b.disabled=false;b.textContent="追加"}});
addEventListener("keydown",e=>{if(e.ctrlKey||e.altKey||e.metaKey||e.target.tagName=="INPUT")return;if(e.key=="j")go(cur+1);else if(e.key=="k")go(cur-1);else if(e.key=="o"&&cur>=0)open(A[cur].href)});
</script>{{end}}</html>`))

func render(s *State, serve bool) string {
	type row struct{ D, Link, Title, View string }
	type grp struct {
		Name, URL, Site string
		Items           []row
	}
	var gs []grp
	total := 0
	for _, f := range s.Feeds {
		var its []Item
		for _, it := range s.Items {
			if it.Feed == f.URL && !it.Read && (strings.HasPrefix(it.Link, "http://") || strings.HasPrefix(it.Link, "https://")) {
				its = append(its, it)
			}
		}
		if len(its) == 0 && !serve { // サーバー表示では未読0でも出す(削除できるように)
			continue
		}
		sort.Slice(its, func(i, j int) bool { return its[i].Date.After(its[j].Date) })
		name := f.Title
		if name == "" {
			name = f.URL
		}
		g := grp{Name: name, URL: f.URL, Site: f.Site}
		if g.Site == "" { // 未取得なら、フィードURLのオリジンで代用
			if u, err := url.Parse(f.URL); err == nil && u.Host != "" {
				g.Site = u.Scheme + "://" + u.Host + "/"
			}
		}
		for _, it := range its {
			t, d := it.Title, ""
			if t == "" {
				t = it.Link
			}
			if !it.Date.IsZero() {
				d = it.Date.Local().Format("01/02")
			}
			g.Items = append(g.Items, row{d, it.Link, t, "/view?u=" + url.QueryEscape(it.Link)})
			total++
		}
		gs = append(gs, g)
	}
	// 未読ありを上、未読0を下。各グループ内は登録順のまま
	sort.SliceStable(gs, func(i, j int) bool { return len(gs[i].Items) > 0 && len(gs[j].Items) == 0 })
	out := filepath.Join(filepath.Dir(statePath), "index.html")
	fh, err := os.Create(out)
	if err != nil {
		die(err)
	}
	defer fh.Close()
	page.Execute(fh, map[string]any{"Groups": gs, "Total": total, "At": time.Now().Format("01/02 15:04"), "Serve": serve})
	return out
}

// systemdListener: ソケット起動(LISTEN_FDS)ならfd 3を受け取る。通常起動はnil
func systemdListener() (net.Listener, error) {
	if os.Getenv("LISTEN_PID") != strconv.Itoa(os.Getpid()) || os.Getenv("LISTEN_FDS") != "1" {
		return nil, nil
	}
	return net.FileListener(os.NewFile(3, "systemd-socket"))
}

var linkTagRe = regexp.MustCompile(`(?i)<link\b[^>]*>`)
var attrRe = regexp.MustCompile(`(?i)\b([a-z-]+)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'>]+))`)

// discover: HTMLページから RSS/Atom の alternate リンクを探す
func discover(page string) ([]string, error) {
	resp, err := client.Get(page)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	base := resp.Request.URL
	var found []string
	for _, tag := range linkTagRe.FindAll(body, -1) {
		at := map[string]string{}
		for _, m := range attrRe.FindAllStringSubmatch(string(tag), -1) {
			v := m[2]
			if v == "" {
				v = m[3]
			}
			if v == "" {
				v = m[4]
			}
			at[strings.ToLower(m[1])] = html.UnescapeString(v)
		}
		t := strings.ToLower(at["type"])
		if strings.Contains(strings.ToLower(at["rel"]), "alternate") && (strings.Contains(t, "rss") || strings.Contains(t, "atom")) && at["href"] != "" {
			if h, err := base.Parse(at["href"]); err == nil && !slices.Contains(found, h.String()) {
				found = append(found, h.String())
			}
		}
	}
	if len(found) == 0 { // <link>広告なし: サイトルートの定番パスを探る
		for _, path := range []string{"/feed", "/feed/", "/feed.xml", "/rss", "/rss.xml", "/atom.xml", "/index.xml", "/index.rdf"} {
			cand := base.ResolveReference(&url.URL{Path: path}).String()
			if _, _, _, err := fetch(cand); err == nil {
				return []string{cand}, nil
			}
		}
		return nil, fmt.Errorf("フィードが見つからない")
	}
	return found, nil
}

// addFeed: URL(フィード直指定/サイトURL)を購読追加。サイトURLならページ内の全フィードを追加。
// 新規分のバックログは既読扱い
func addFeed(s *State, u string) ([]Feed, error) {
	u = strings.TrimSpace(u)
	if pu, err := url.Parse(u); err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Host == "" {
		return nil, fmt.Errorf("http(s)のURLを入力")
	}
	if hasFeed(s, u) {
		return nil, fmt.Errorf("登録済み")
	}
	var added []Feed
	if t, _, site, err := fetch(u); err == nil {
		added = append(added, Feed{URL: u, Title: t, Site: site})
	} else {
		urls, derr := discover(u)
		if derr != nil {
			return nil, fmt.Errorf("フィードが見つからない(%v)", err)
		}
		for _, du := range urls {
			if hasFeed(s, du) || slices.ContainsFunc(added, func(f Feed) bool { return feedKey(f.URL) == feedKey(du) }) {
				continue
			}
			if t, _, site, err := fetch(du); err == nil {
				added = append(added, Feed{URL: du, Title: t, Site: site})
			}
		}
		if len(added) == 0 {
			return nil, fmt.Errorf("登録済み、または取得できない")
		}
	}
	s.Feeds = append(s.Feeds, added...)
	s.save()
	check(s)
	return added, nil
}

func dropFeed(s *State, u string) {
	for i, f := range s.Feeds {
		if f.URL == u {
			s.Feeds = append(s.Feeds[:i], s.Feeds[i+1:]...)
			break
		}
	}
	for k, it := range s.Items {
		if it.Feed == u {
			delete(s.Items, k)
		}
	}
	s.save()
}

// guard: ループバック名以外のHost(DNSリバインディング)と、別オリジンからのPOST(CSRF)を拒否
func guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("Origin") != "http://"+r.Host {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// publicOnly: 接続先がグローバルアドレスでなければ拒否(リダイレクト・DNS解決後も有効)
func publicOnly(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	ip := ap.Addr().Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || cgnat.Contains(ip) {
		return fmt.Errorf("blocked address: %s", ip)
	}
	return nil
}

// viewClient: 記事中継用。ローカル/LAN宛ては接続しない
var viewClient = &http.Client{
	Timeout:   20 * time.Second,
	Transport: &http.Transport{DialContext: (&net.Dialer{Timeout: 10 * time.Second, Control: publicOnly}).DialContext},
}

func bareHost(h string) string { return strings.TrimPrefix(strings.ToLower(h), "www.") }

// 中継ページ内クリック: 同一サイトは枠内で/view経由遷移、他サイトは新規タブ
const navScript = `<script%s>addEventListener("click",function(e){var a=e.target.closest&&e.target.closest("a[href]");if(!a||e.defaultPrevented||e.ctrlKey||e.metaKey||e.shiftKey||e.button)return;var u;try{u=new URL(a.href)}catch(_){return}if(u.protocol!="http:"&&u.protocol!="https:")return;e.preventDefault();var b=new URL(document.baseURI);if(u.hash&&u.href.split("#")[0]==b.href.split("#")[0]){var t=document.getElementById(decodeURIComponent(u.hash.slice(1)));if(t)t.scrollIntoView();return}var h=function(x){return x.replace(/^www\./,"")};if(h(u.hostname)==h(b.hostname))location.href="%s/view?u="+encodeURIComponent(u.href)+"%s";else window.open(u.href,"_blank","noopener")},true)</script>`

// 中継ページはsandbox(不透明オリジン)+<base>のため history/storage/cookie が例外を投げ、
// JSで描画するサイトは画面ごと落ちる。例外を握り、storageはメモリ上の代用品にする
const shimScript = `<script>(function(){["pushState","replaceState"].forEach(function(n){var f=history[n];history[n]=function(){try{return f.apply(this,arguments)}catch(_){}}});["localStorage","sessionStorage"].forEach(function(n){try{window[n].length}catch(_){var m=new Map();Object.defineProperty(window,n,{value:{getItem:function(k){return m.has(k)?m.get(k):null},setItem:function(k,v){m.set(k,String(v))},removeItem:function(k){m.delete(k)},clear:function(){m.clear()},key:function(i){return Array.from(m.keys())[i]||null},get length(){return m.size}}})}});try{document.cookie}catch(_){Object.defineProperty(document,"cookie",{get:function(){return""},set:function(){}})}})()</script>`

var headRe = regexp.MustCompile(`(?i)<head[^>]*>`)

const defAddr = "127.0.0.1:8765"
const idleLimit = 15 * time.Minute

func serve(addr string) {
	var mu sync.Mutex
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	go func() { // 無操作が続いたら自動終了
		for range time.Tick(30 * time.Second) {
			if time.Since(time.Unix(0, last.Load())) > idleLimit {
				os.Exit(0)
			}
		}
	}()
	touch := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { last.Store(time.Now().UnixNano()); h(w, r) }
	}
	http.HandleFunc("/", touch(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		path := render(load(), true)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Frame-Options", "DENY")
		http.ServeFile(w, r, path)
	}))
	http.HandleFunc("/view", touch(func(w http.ResponseWriter, r *http.Request) {
		u := r.URL.Query().Get("u")
		pu, perr := url.Parse(u)
		if perr != nil || (pu.Scheme != "http" && pu.Scheme != "https") {
			http.Error(w, "bad url", http.StatusBadRequest)
			return
		}
		// 購読記事と同じホストのみ中継(オープンプロキシ化防止)
		mu.Lock()
		ok := false
		for _, it := range load().Items {
			if l, err := url.Parse(it.Link); err == nil && bareHost(l.Hostname()) == bareHost(pu.Hostname()) {
				ok = true
				break
			}
		}
		mu.Unlock()
		if !ok {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		req, _ := http.NewRequestWithContext(r.Context(), "GET", u, nil)
		req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) literalfeed/0.1")
		resp, err := viewClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		ct := resp.Header.Get("Content-Type")
		if !strings.HasPrefix(strings.ToLower(ct), "text/html") {
			http.Redirect(w, r, u, http.StatusFound)
			return
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
		// 既定はサイト側スクリプトを止める(CSPでnonce付きの自前スクリプトだけ許可)。js=1で全許可
		csp := "sandbox allow-scripts allow-popups allow-popups-to-escape-sandbox allow-forms"
		var inject string
		if r.URL.Query().Get("js") == "1" {
			inject = shimScript + fmt.Sprintf(navScript, "", "http://"+r.Host, "&js=1")
		} else {
			nonce := rand.Text()
			csp += "; script-src 'nonce-" + nonce + "'"
			inject = fmt.Sprintf(navScript, ` nonce="`+nonce+`"`, "http://"+r.Host, "")
		}
		base := []byte(`<base href="` + html.EscapeString(resp.Request.URL.String()) + `">` + inject)
		pos := 0
		if loc := headRe.FindIndex(body); loc != nil {
			pos = loc[1]
		}
		out := append(append(append([]byte{}, body[:pos]...), base...), body[pos:]...)
		h := w.Header()
		h.Set("Content-Type", ct)
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Security-Policy", csp)
		w.Write(out)
	}))
	http.HandleFunc("/read", touch(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		st := load()
		if r.FormValue("all") == "1" {
			markRead(st)
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		if it, ok := st.Items[r.FormValue("u")]; ok && !it.Read {
			it.Read = true
			st.Items[it.Link] = it
			st.save()
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	http.HandleFunc("/add", touch(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		fs, err := addFeed(load(), r.FormValue("url"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		for _, f := range fs {
			fmt.Fprintln(w, f.Title)
		}
	}))
	http.HandleFunc("/rm", touch(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		dropFeed(load(), r.FormValue("url"))
		w.WriteHeader(http.StatusNoContent)
	}))
	http.HandleFunc("/rewind", touch(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		since, err := time.ParseInLocation("20060102", strings.TrimSpace(r.FormValue("date")), time.Local)
		if err != nil {
			http.Error(w, "日付はyyyymmdd形式", http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		rewind(load(), since)
		http.Redirect(w, r, "/", http.StatusSeeOther)
	}))
	http.HandleFunc("/import", touch(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
		f, _, err := r.FormFile("file")
		if err != nil {
			http.Error(w, "ファイルを読めない", http.StatusBadRequest)
			return
		}
		defer f.Close()
		b, err := io.ReadAll(f)
		if err != nil {
			http.Error(w, "ファイルを読めない", http.StatusBadRequest)
			return
		}
		feeds, err := parseOPML(b)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		st := load()
		n := mergeFeeds(st, feeds)
		if n > 0 {
			st.save()
			check(st) // 新規フィードのバックログは既読扱いで取り込まれる
		}
		fmt.Fprintf(w, "%d件追加(登録済み・対象外 %d件)", n, len(feeds)-n)
	}))
	http.HandleFunc("/export.opml", touch(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		st := load()
		mu.Unlock()
		w.Header().Set("Content-Type", "text/x-opml; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="literalfeed-`+time.Now().Format("20060102")+`.opml"`)
		w.Write(exportOPML(st))
	}))
	http.HandleFunc("/refresh", touch(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		mu.Lock()
		check(load())
		mu.Unlock()
		http.Redirect(w, r, "/", http.StatusSeeOther)
	}))
	ln, err := systemdListener()
	if err != nil {
		die(err)
	}
	if ln == nil {
		if ln, err = net.Listen("tcp", addr); err != nil {
			die(err)
		}
	}
	fmt.Println("listening on", ln.Addr())
	die(http.Serve(ln, guard(http.DefaultServeMux)))
}

// ensureServer: 未起動ならデタッチして起動(無操作で自動終了)
func ensureServer() {
	if c, err := net.DialTimeout("tcp", defAddr, 300*time.Millisecond); err == nil {
		c.Close()
		return
	}
	exe, err := os.Executable()
	if err != nil {
		die(err)
	}
	cmd := exec.Command(exe, "serve", defAddr)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		die(err)
	}
	for i := 0; i < 20; i++ {
		time.Sleep(100 * time.Millisecond)
		if c, err := net.DialTimeout("tcp", defAddr, 200*time.Millisecond); err == nil {
			c.Close()
			return
		}
	}
}

func open(path string) {
	cmd := exec.Command("xdg-open", path)
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "open失敗:", err)
		return
	}
	go cmd.Wait()
	time.Sleep(200 * time.Millisecond)
}

// rewind: since以降の日付の記事を未読に戻す
func rewind(s *State, since time.Time) {
	for k, it := range s.Items {
		if !it.Date.IsZero() && !it.Date.Before(since) {
			it.Read = false
			s.Items[k] = it
		}
	}
	s.save()
}

func markRead(s *State) {
	for k, it := range s.Items {
		it.Read = true
		s.Items[k] = it
	}
	s.save()
}

type opmlOutline struct {
	XMLURL   string        `xml:"xmlUrl,attr"`
	HTMLURL  string        `xml:"htmlUrl,attr"`
	Title    string        `xml:"title,attr"`
	Text     string        `xml:"text,attr"`
	Children []opmlOutline `xml:"outline"`
}

// parseOPML: フォルダ(入れ子)をたどってフィード一覧を取り出す。ルートがopmlでなければエラー
func parseOPML(b []byte) ([]Feed, error) {
	var o struct {
		XMLName xml.Name      `xml:"opml"`
		Body    []opmlOutline `xml:"body>outline"`
	}
	dec := xml.NewDecoder(bytes.NewReader(b))
	dec.CharsetReader = func(string, io.Reader) (io.Reader, error) { return bytes.NewReader(b), nil }
	if err := dec.Decode(&o); err != nil {
		return nil, fmt.Errorf("OPMLとして読めない")
	}
	var out []Feed
	var walk func([]opmlOutline)
	walk = func(os []opmlOutline) {
		for _, x := range os {
			if x.XMLURL != "" {
				t := x.Title
				if t == "" {
					t = x.Text
				}
				out = append(out, Feed{URL: x.XMLURL, Title: t, Site: x.HTMLURL})
			}
			walk(x.Children)
		}
	}
	walk(o.Body)
	return out, nil
}

// mergeFeeds: http(s)のURLだけを、未登録・ファイル内で重複なしで追加。追加数を返す
func mergeFeeds(s *State, feeds []Feed) int {
	n := 0
	for _, f := range feeds {
		f.URL = strings.TrimSpace(f.URL)
		pu, err := url.Parse(f.URL)
		if err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Host == "" || hasFeed(s, f.URL) {
			continue
		}
		if su, err := url.Parse(f.Site); err != nil || (su.Scheme != "http" && su.Scheme != "https") || su.Host == "" {
			f.Site = ""
		}
		s.Feeds = append(s.Feeds, f)
		n++
	}
	return n
}

func exportOPML(s *State) []byte {
	type outline struct {
		XMLName xml.Name `xml:"outline"`
		Type    string   `xml:"type,attr"`
		Text    string   `xml:"text,attr"`
		Title   string   `xml:"title,attr"`
		XMLURL  string   `xml:"xmlUrl,attr"`
		HTMLURL string   `xml:"htmlUrl,attr,omitempty"`
	}
	var doc struct {
		XMLName xml.Name  `xml:"opml"`
		Version string    `xml:"version,attr"`
		Title   string    `xml:"head>title"`
		Body    []outline `xml:"body>outline"`
	}
	doc.Version = "2.0"
	doc.Title = "LiteralFeed subscriptions"
	for _, f := range s.Feeds {
		if f.Private {
			continue
		}
		t := f.Title
		if t == "" {
			t = f.URL
		}
		doc.Body = append(doc.Body, outline{Type: "rss", Text: t, Title: t, XMLURL: f.URL, HTMLURL: f.Site})
	}
	out, _ := xml.MarshalIndent(doc, "", "  ")
	return append([]byte(xml.Header), append(out, '\n')...)
}

func importOPML(s *State, path string) {
	b, err := os.ReadFile(path)
	if err != nil {
		die(err)
	}
	feeds, err := parseOPML(b)
	if err != nil {
		die(err)
	}
	n := mergeFeeds(s, feeds)
	s.save()
	fmt.Printf("%d件追加(登録済み・対象外 %d件)\n", n, len(feeds)-n)
}

// feedKey: http/https、www.、ホストの大小文字、末尾/ の違いを無視した比較用キー
func feedKey(u string) string {
	p, err := url.Parse(strings.TrimSpace(u))
	if err != nil || p.Host == "" {
		return u
	}
	k := bareHost(p.Host) + strings.TrimRight(p.EscapedPath(), "/")
	if p.RawQuery != "" {
		k += "?" + p.RawQuery
	}
	return k
}

func hasFeed(s *State, u string) bool {
	k := feedKey(u)
	return slices.ContainsFunc(s.Feeds, func(f Feed) bool { return feedKey(f.URL) == k })
}

const usage = `literalfeed            更新チェック→サーバー起動(無操作15分で自動終了)→ブラウザで開く(既読は記事クリック時)
literalfeed html       チェック+HTML生成のみ(パス出力)
literalfeed serve [ADDR] ローカルサーバー(既定127.0.0.1:8765)。更新ボタン付き
literalfeed term       チェック+ターミナル表示
literalfeed show       チェックせず現在の未読を開く(サーバー起動)
literalfeed add URL    購読追加
literalfeed rm URL|N   購読削除
literalfeed ls         購読一覧
literalfeed read       全部既読
literalfeed opml FILE  OPML取込
literalfeed export [FILE] OPML書き出し(省略時は標準出力)`

func main() {
	dir := filepath.Join(os.Getenv("HOME"), ".local/share/literalfeed")
	os.MkdirAll(dir, 0o755)
	statePath = filepath.Join(dir, "state.json")
	s := load()
	args := os.Args[1:]
	cmd := ""
	if len(args) > 0 {
		cmd = args[0]
	}
	switch cmd {
	case "", "check":
		check(s)
		ensureServer()
		open("http://" + defAddr)
	case "html": // 再生成のみ(ブラウザ起動なし・既読化なし)
		check(s)
		fmt.Println(render(s, false))
	case "show":
		ensureServer()
		open("http://" + defAddr)
	case "serve":
		addr := defAddr
		if len(args) > 1 {
			addr = args[1]
		}
		serve(addr)
	case "term":
		check(s)
		show(s)
	case "read":
		markRead(s)
	case "add":
		if len(args) < 2 {
			die(fmt.Errorf("URL必要"))
		}
		fs, err := addFeed(s, args[1])
		if err != nil {
			die(err)
		}
		for _, f := range fs {
			fmt.Println("追加:", f.Title, f.URL)
		}
	case "rm":
		if len(args) < 2 {
			die(fmt.Errorf("URLか番号必要"))
		}
		idx := -1
		if n, err := strconv.Atoi(args[1]); err == nil && n >= 1 && n <= len(s.Feeds) {
			idx = n - 1
		} else {
			for i, f := range s.Feeds {
				if f.URL == args[1] {
					idx = i
				}
			}
		}
		if idx < 0 {
			die(fmt.Errorf("該当なし"))
		}
		dropFeed(s, s.Feeds[idx].URL)
	case "ls":
		for i, f := range s.Feeds {
			fmt.Printf("%2d  %s  \x1b[2m%s\x1b[0m\n", i+1, f.Title, f.URL)
		}
	case "opml":
		if len(args) < 2 {
			die(fmt.Errorf("FILE必要"))
		}
		importOPML(s, args[1])
	case "export":
		out := exportOPML(s)
		if len(args) > 1 {
			if err := os.WriteFile(args[1], out, 0o644); err != nil {
				die(err)
			}
			return
		}
		os.Stdout.Write(out)
	default:
		fmt.Println(usage)
	}
}
