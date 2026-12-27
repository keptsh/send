// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 kept contributors

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSMTP is a minimal SMTP server that records messages.
type fakeSMTP struct {
	ln   net.Listener
	mu   sync.Mutex
	msgs []struct{ From, To, Data string }
	fail string // reject RCPT for this address
}

func startSMTP(t *testing.T) *fakeSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSMTP{ln: ln}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f
}

func (f *fakeSMTP) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	say := func(s string) { io.WriteString(c, s+"\r\n") }
	say("220 fake ESMTP")
	var from, to string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
			say("250-fake")
			say("250 8BITMIME")
		case strings.HasPrefix(cmd, "MAIL FROM:"):
			from = addrArg(line, 10)
			say("250 OK")
		case strings.HasPrefix(cmd, "RCPT TO:"):
			to = addrArg(line, 8)
			if to == f.fail {
				say("550 no such user")
				continue
			}
			say("250 OK")
		case cmd == "DATA":
			say("354 go ahead")
			var data strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				data.WriteString(strings.TrimPrefix(l, "."))
			}
			f.mu.Lock()
			f.msgs = append(f.msgs, struct{ From, To, Data string }{from, to, data.String()})
			f.mu.Unlock()
			say("250 queued")
		case cmd == "RSET", cmd == "NOOP":
			say("250 OK")
		case cmd == "QUIT":
			say("221 bye")
			return
		default:
			say("502 not implemented")
		}
	}
}

// addrArg extracts the <address> after a MAIL FROM:/RCPT TO: verb,
// ignoring ESMTP parameters such as BODY=8BITMIME.
func addrArg(line string, skip int) string {
	f := strings.Fields(strings.TrimSpace(line)[skip:])
	if len(f) == 0 {
		return ""
	}
	return strings.Trim(f[0], "<>")
}

type client struct {
	t   *testing.T
	url string
	key string
}

func (c client) call(method, path string, body any, out any) int {
	c.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.url+path, rd)
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			c.t.Fatalf("%s %s: bad JSON %q", method, path, raw)
		}
	}
	return resp.StatusCode
}

func newServer(t *testing.T, sender Sender) (*Server, client) {
	t.Helper()
	st, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Store: st, APIKey: "k", From: "News <news@example.com>", Rate: 200, Sender: sender}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	s.PublicURL = ts.URL
	return s, client{t, ts.URL, "k"}
}

func TestHealthzAndAuth(t *testing.T) {
	_, c := newServer(t, nil)
	var h map[string]any
	if code := (client{t, c.url, ""}).call("GET", "/healthz", nil, &h); code != 200 || h["service"] != "send" || h["ok"] != true {
		t.Fatalf("healthz %d %v", code, h)
	}
	var e map[string]string
	if code := (client{t, c.url, "bad"}).call("GET", "/contacts", nil, &e); code != 401 || e["error"] == "" {
		t.Fatalf("auth %d %v", code, e)
	}
}

func TestRender(t *testing.T) {
	vars := map[string]string{"name": "<Ada>", "plan": "pro"}
	if got := render("Hi {{ name }}, plan={{plan}}, x={{missing}}", vars, false); got != "Hi <Ada>, plan=pro, x=" {
		t.Fatalf("text render %q", got)
	}
	if got := render("<b>{{name}}</b>", vars, true); got != "<b>&lt;Ada&gt;</b>" {
		t.Fatalf("html render %q", got)
	}
}

func TestUnsubToken(t *testing.T) {
	tok := unsubToken("s3cret", "abc123")
	if id, ok := parseUnsubToken("s3cret", tok); !ok || id != "abc123" {
		t.Fatalf("roundtrip %v %v", id, ok)
	}
	if _, ok := parseUnsubToken("other", tok); ok {
		t.Fatal("accepted token signed with another secret")
	}
	if _, ok := parseUnsubToken("s3cret", "abc123-deadbeef"); ok {
		t.Fatal("accepted forged token")
	}
}

func TestContactsSegmentsTemplates(t *testing.T) {
	_, c := newServer(t, nil)
	if code := c.call("POST", "/contacts", map[string]any{"email": "not-an-email"}, nil); code != 400 {
		t.Fatalf("bad email %d", code)
	}
	var ct Contact
	if code := c.call("POST", "/contacts", map[string]any{"email": "Ada@Example.com", "name": "Ada", "tags": []string{"beta", "vip"}}, &ct); code != 201 || ct.Email != "ada@example.com" {
		t.Fatalf("create %d %+v", code, ct)
	}
	if code := c.call("POST", "/contacts", map[string]any{"email": "ada@example.com"}, nil); code != 409 {
		t.Fatalf("dup %d", code)
	}
	c.call("POST", "/contacts", map[string]any{"email": "bob@example.com", "tags": []string{"beta"}}, nil)

	var list struct{ Contacts []Contact }
	c.call("GET", "/contacts?tag=vip", nil, &list)
	if len(list.Contacts) != 1 {
		t.Fatalf("tag filter %+v", list)
	}

	var all, vip Segment
	c.call("POST", "/segments", map[string]any{"name": "beta", "tags": []string{"beta"}}, &all)
	c.call("POST", "/segments", map[string]any{"name": "beta vips", "tags": []string{"beta", "vip"}, "match": "all"}, &vip)
	c.call("GET", "/segments/"+all.ID+"/contacts", nil, &list)
	if len(list.Contacts) != 2 {
		t.Fatalf("any-segment %d", len(list.Contacts))
	}
	c.call("GET", "/segments/"+vip.ID+"/contacts", nil, &list)
	if len(list.Contacts) != 1 || list.Contacts[0].Email != "ada@example.com" {
		t.Fatalf("all-segment %+v", list)
	}

	var tpl Template
	if code := c.call("POST", "/templates", map[string]any{"name": "t"}, nil); code != 400 {
		t.Fatalf("incomplete template %d", code)
	}
	c.call("POST", "/templates", map[string]any{"name": "welcome", "subject": "Hi {{name}}", "text": "Hello {{name}}", "html": "<p>{{name}}</p>"}, &tpl)
	var prev map[string]string
	if code := c.call("POST", "/templates/"+tpl.ID+"/preview", map[string]any{"vars": map[string]string{"name": "A&B"}}, &prev); code != 200 ||
		prev["subject"] != "Hi A&B" || prev["html"] != "<p>A&amp;B</p>" {
		t.Fatalf("preview %d %v", code, prev)
	}
	if code := c.call("DELETE", "/segments/"+vip.ID, nil, nil); code != 204 {
		t.Fatalf("delete segment %d", code)
	}
	if code := c.call("GET", "/segments/"+vip.ID, nil, nil); code != 404 {
		t.Fatalf("deleted segment %d", code)
	}
}

func waitSent(t *testing.T, c client, id string) Campaign {
	t.Helper()
	var cp Campaign
	for i := 0; i < 200; i++ {
		c.call("GET", "/campaigns/"+id, nil, &cp)
		if cp.Status == "sent" {
			return cp
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("campaign did not finish: %+v", cp)
	return cp
}

func TestCampaignOverSMTPWithUnsubscribe(t *testing.T) {
	smtpSrv := startSMTP(t)
	host, portStr, _ := net.SplitHostPort(smtpSrv.ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	smtpSrv.fail = "bounce@example.com"
	s, c := newServer(t, SMTPSender{Host: host, Port: port})

	for _, e := range []string{"ada@example.com", "bob@example.com", "bounce@example.com", "eve@example.com"} {
		tags := []string{"news"}
		if e == "eve@example.com" {
			tags = []string{"other"}
		}
		c.call("POST", "/contacts", map[string]any{"email": e, "name": strings.Split(e, "@")[0], "tags": tags, "attributes": map[string]string{"city": "Hobart"}}, nil)
	}
	var seg Segment
	c.call("POST", "/segments", map[string]any{"name": "news", "tags": []string{"news"}}, &seg)
	var tpl Template
	c.call("POST", "/templates", map[string]any{
		"name": "n", "subject": "News for {{name}}",
		"text": "Hi {{name}} in {{city}}. Unsubscribe: {{unsubscribe_url}}",
		"html": "<p>Hi {{name}}</p><a href=\"{{unsubscribe_url}}\">unsubscribe</a>",
	}, &tpl)
	var cp Campaign
	if code := c.call("POST", "/campaigns", map[string]any{"name": "Dec", "template_id": "nope"}, nil); code != 400 {
		t.Fatalf("bad template id %d", code)
	}
	c.call("POST", "/campaigns", map[string]any{"name": "Dec", "template_id": tpl.ID, "segment_id": seg.ID}, &cp)
	if code := c.call("POST", "/campaigns/"+cp.ID+"/send", nil, &cp); code != 202 || cp.Total != 3 {
		t.Fatalf("send %d %+v", code, cp)
	}
	cp = waitSent(t, c, cp.ID)
	if cp.Sent != 2 || cp.Failed != 1 {
		t.Fatalf("counts %+v", cp)
	}
	if code := c.call("POST", "/campaigns/"+cp.ID+"/send", nil, nil); code != 409 {
		t.Fatalf("resend %d", code)
	}

	smtpSrv.mu.Lock()
	msgs := smtpSrv.msgs
	smtpSrv.mu.Unlock()
	if len(msgs) != 2 {
		t.Fatalf("smtp got %d messages", len(msgs))
	}
	var adaMsg string
	for _, m := range msgs {
		if m.From != "news@example.com" {
			t.Fatalf("envelope from %q", m.From)
		}
		if m.To == "ada@example.com" {
			adaMsg = m.Data
		}
	}
	parsed, err := mail.ReadMessage(strings.NewReader(adaMsg))
	if err != nil {
		t.Fatal(err)
	}
	if subj, _ := new(mime.WordDecoder).DecodeHeader(parsed.Header.Get("Subject")); subj != "News for ada" {
		t.Fatalf("subject %q", subj)
	}
	unsubHdr := strings.Trim(parsed.Header.Get("List-Unsubscribe"), "<>")
	if !strings.HasPrefix(unsubHdr, c.url+"/unsubscribe/") {
		t.Fatalf("List-Unsubscribe %q", unsubHdr)
	}
	_, params, _ := mime.ParseMediaType(parsed.Header.Get("Content-Type"))
	mr := multipart.NewReader(parsed.Body, params["boundary"])
	p, err := mr.NextPart()
	if err != nil {
		t.Fatal(err)
	}
	text, _ := io.ReadAll(quotedprintable.NewReader(p))
	if !strings.Contains(string(text), "Hi ada in Hobart. Unsubscribe: "+unsubHdr) {
		t.Fatalf("text part %q", text)
	}

	var logs struct{ Log []LogEntry }
	c.call("GET", "/log?campaign_id="+cp.ID+"&status=failed", nil, &logs)
	if len(logs.Log) != 1 || logs.Log[0].Email != "bounce@example.com" || logs.Log[0].Error == "" {
		t.Fatalf("log %+v", logs)
	}

	// Unsubscribe link works without the API key, then the contact is excluded.
	resp, err := http.PostForm(unsubHdr, url.Values{"confirm": {"1"}})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "ada@example.com has been unsubscribed") {
		t.Fatalf("unsubscribe %d %s", resp.StatusCode, body)
	}
	if resp, _ := http.Post(c.url+"/unsubscribe/bogus-123", "", nil); resp.StatusCode != 404 {
		t.Fatalf("bogus unsubscribe %d", resp.StatusCode)
	}
	var cp2 Campaign
	c.call("POST", "/campaigns", map[string]any{"name": "Jan", "template_id": tpl.ID, "segment_id": seg.ID}, &cp2)
	c.call("POST", "/campaigns/"+cp2.ID+"/send", nil, &cp2)
	if cp2.Total != 2 {
		t.Fatalf("unsubscribed contact still targeted: %+v", cp2)
	}
	waitSent(t, c, cp2.ID)

	// State survives a restart.
	st2, err := OpenStore(s.Store.path[:strings.LastIndex(s.Store.path, "/")])
	if err != nil {
		t.Fatal(err)
	}
	if len(st2.s.Contacts) != 4 || len(st2.s.Log) != 5 || st2.s.UnsubSecret != s.Store.s.UnsubSecret {
		t.Fatalf("persisted contacts=%d log=%d", len(st2.s.Contacts), len(st2.s.Log))
	}
}

type countingSender struct {
	mu    sync.Mutex
	times []time.Time
}

func (c *countingSender) Send(from, to string, msg []byte) error {
	c.mu.Lock()
	c.times = append(c.times, time.Now())
	c.mu.Unlock()
	return nil
}

func TestRateLimit(t *testing.T) {
	cs := &countingSender{}
	s, c := newServer(t, cs)
	s.Rate = 20 // one every 50ms
	for i := 0; i < 5; i++ {
		c.call("POST", "/contacts", map[string]any{"email": "u" + strconv.Itoa(i) + "@example.com"}, nil)
	}
	var tpl Template
	c.call("POST", "/templates", map[string]any{"name": "t", "subject": "s", "text": "b"}, &tpl)
	var cp Campaign
	c.call("POST", "/campaigns", map[string]any{"name": "r", "template_id": tpl.ID}, &cp)
	c.call("POST", "/campaigns/"+cp.ID+"/send", nil, nil)
	cp = waitSent(t, c, cp.ID)
	if cp.Sent != 5 {
		t.Fatalf("sent %d", cp.Sent)
	}
	if span := cs.times[4].Sub(cs.times[0]); span < 180*time.Millisecond {
		t.Fatalf("5 sends at 20/s took only %v", span)
	}
}

func TestSendWithoutSMTP(t *testing.T) {
	_, c := newServer(t, nil)
	var tpl Template
	c.call("POST", "/templates", map[string]any{"name": "t", "subject": "s", "text": "b"}, &tpl)
	var cp Campaign
	c.call("POST", "/campaigns", map[string]any{"name": "x", "template_id": tpl.ID}, &cp)
	var e map[string]string
	if code := c.call("POST", "/campaigns/"+cp.ID+"/send", nil, &e); code != 503 || !strings.Contains(e["error"], "SMTP") {
		t.Fatalf("no smtp %d %v", code, e)
	}
}

// Mail scanners open every link in a message, so opening the link must not
// unsubscribe anyone by itself.
func TestOpeningUnsubscribeLinkOnlyAsks(t *testing.T) {
	s, c := newServer(t, nil)
	var ct Contact
	c.call("POST", "/contacts", map[string]any{"email": "a@example.com"}, &ct)
	link := s.PublicURL + "/unsubscribe/" + unsubToken(s.Store.s.UnsubSecret, ct.ID)
	resp, err := http.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(page), `method="post"`) {
		t.Fatalf("page: %d %s", resp.StatusCode, page)
	}
	c.call("GET", "/contacts/"+ct.ID, nil, &ct)
	if ct.Unsubscribed {
		t.Fatal("a GET unsubscribed the contact")
	}
	resp, err = http.Post(link, "application/x-www-form-urlencoded", strings.NewReader("confirm=1"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if ctype := resp.Header.Get("Content-Type"); resp.StatusCode != 200 || !strings.HasPrefix(ctype, "text/html") {
		t.Fatalf("confirm: %d %s", resp.StatusCode, ctype)
	}
	c.call("GET", "/contacts/"+ct.ID, nil, &ct)
	if !ct.Unsubscribed {
		t.Fatal("confirming did not unsubscribe")
	}
}

// Editing a contact must not quietly put someone back on the list.
func TestEditingContactKeepsUnsubscribed(t *testing.T) {
	_, c := newServer(t, nil)
	var ct Contact
	c.call("POST", "/contacts", map[string]any{"email": "a@example.com", "unsubscribed": true}, &ct)
	c.call("PUT", "/contacts/"+ct.ID, map[string]any{"email": "a@example.com", "name": "Ada"}, &ct)
	if !ct.Unsubscribed || ct.Name != "Ada" {
		t.Fatalf("after edit: %+v", ct)
	}
	c.call("PUT", "/contacts/"+ct.ID, map[string]any{"email": "a@example.com", "unsubscribed": false}, &ct)
	if ct.Unsubscribed {
		t.Fatal("explicit resubscribe ignored")
	}
}

func TestFromNameIsEncoded(t *testing.T) {
	raw, err := Message{From: "Zoë <z@example.com>", To: "a@example.com", Subject: "s", Text: "t"}.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	head, _, _ := strings.Cut(string(raw), "\r\n\r\n")
	for _, b := range []byte(head) {
		if b > 126 {
			t.Fatalf("raw non-ASCII byte in headers: %q", head)
		}
	}
}

// A mail server that accepts the connection and then says nothing used to
// leave a campaign "sending" forever.
func TestSilentSMTPServerTimesOut(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	old := smtpTimeout
	smtpTimeout = 200 * time.Millisecond
	defer func() { smtpTimeout = old }()
	done := make(chan error, 1)
	go func() {
		done <- SMTPSender{Host: "127.0.0.1", Port: l.Addr().(*net.TCPAddr).Port}.Send("a@example.com", "b@example.com", []byte("x"))
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("no error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Send is stuck")
	}
}
