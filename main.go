// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 kept contributors

// Command send is a self-hostable replacement for Amazon Pinpoint email:
// contacts, tag segments, templates and rate-limited SMTP campaigns.
package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"html/template"
	"log"
	"net/http"
	"net/mail"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	serviceName = "send"
	version     = "0.1.0"
)

func main() {
	dataDir := envOr("KEPT_DATA", "./data")
	st, err := OpenStore(dataDir)
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	port := envOr("PORT", "8087")
	srv := &Server{
		Store:     st,
		APIKey:    os.Getenv("KEPT_API_KEY"),
		From:      os.Getenv("KEPT_SMTP_FROM"),
		PublicURL: strings.TrimRight(envOr("KEPT_PUBLIC_URL", "http://localhost:"+port), "/"),
		Rate:      10,
	}
	if v, err := strconv.ParseFloat(os.Getenv("KEPT_SEND_RATE"), 64); err == nil && v > 0 {
		srv.Rate = v
	}
	if h := os.Getenv("KEPT_SMTP_HOST"); h != "" {
		p, _ := strconv.Atoi(envOr("KEPT_SMTP_PORT", "587"))
		srv.Sender = SMTPSender{Host: h, Port: p, User: os.Getenv("KEPT_SMTP_USER"), Pass: os.Getenv("KEPT_SMTP_PASS")}
	}
	log.Printf("%s %s listening on :%s (data %s, smtp %v)", serviceName, version, port, dataDir, srv.Sender != nil)
	hs := &http.Server{Addr: ":" + port, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(hs.ListenAndServe())
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// Server holds handlers and config.
type Server struct {
	Store     *Store
	APIKey    string
	From      string  // default From address
	PublicURL string  // base for unsubscribe links
	Rate      float64 // max emails per second per campaign
	Sender    Sender  // nil when SMTP is not configured
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "service": serviceName, "version": version})
	})
	mux.HandleFunc("POST /contacts", s.createContact)
	mux.HandleFunc("GET /contacts", s.listContacts)
	mux.HandleFunc("GET /contacts/{id}", s.getContact)
	mux.HandleFunc("PUT /contacts/{id}", s.updateContact)
	mux.HandleFunc("DELETE /contacts/{id}", s.deleteContact)
	mux.HandleFunc("POST /segments", s.putSegment)
	mux.HandleFunc("GET /segments", s.listSegments)
	mux.HandleFunc("GET /segments/{id}", s.getSegment)
	mux.HandleFunc("PUT /segments/{id}", s.putSegment)
	mux.HandleFunc("DELETE /segments/{id}", s.deleteSegment)
	mux.HandleFunc("GET /segments/{id}/contacts", s.segmentContacts)
	mux.HandleFunc("POST /templates", s.putTemplate)
	mux.HandleFunc("GET /templates", s.listTemplates)
	mux.HandleFunc("GET /templates/{id}", s.getTemplate)
	mux.HandleFunc("PUT /templates/{id}", s.putTemplate)
	mux.HandleFunc("DELETE /templates/{id}", s.deleteTemplate)
	mux.HandleFunc("POST /templates/{id}/preview", s.previewTemplate)
	mux.HandleFunc("POST /campaigns", s.createCampaign)
	mux.HandleFunc("GET /campaigns", s.listCampaigns)
	mux.HandleFunc("GET /campaigns/{id}", s.getCampaign)
	mux.HandleFunc("POST /campaigns/{id}/send", s.sendCampaign)
	mux.HandleFunc("GET /log", s.getLog)
	mux.HandleFunc("GET /unsubscribe/{token}", s.unsubscribe)
	mux.HandleFunc("POST /unsubscribe/{token}", s.unsubscribe)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { writeErr(w, 404, "not found") })
	return s.auth(mux)
}

// auth requires the API key everywhere except /healthz and the signed
// unsubscribe links that recipients click.
func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.APIKey == "" || r.URL.Path == "/healthz" || strings.HasPrefix(r.URL.Path, "/unsubscribe/") {
			next.ServeHTTP(w, r)
			return
		}
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.APIKey)) != 1 {
			writeErr(w, http.StatusUnauthorized, "missing or invalid API key")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ---- contacts ----

type contactInput struct {
	Email        string            `json:"email"`
	Name         string            `json:"name"`
	Tags         []string          `json:"tags"`
	Attributes   map[string]string `json:"attributes"`
	Unsubscribed *bool             `json:"unsubscribed"` // nil on update keeps the current value
}

func (in *contactInput) normalize() error {
	a, err := mail.ParseAddress(in.Email)
	if err != nil || a.Address != strings.TrimSpace(in.Email) {
		return errors.New("a valid email address is required")
	}
	in.Email = strings.ToLower(a.Address)
	if in.Tags == nil {
		in.Tags = []string{}
	}
	if in.Attributes == nil {
		in.Attributes = map[string]string{}
	}
	return nil
}

func (s *Server) emailTaken(email, exceptID string) bool {
	for _, c := range s.Store.s.Contacts {
		if c.Email == email && c.ID != exceptID {
			return true
		}
	}
	return false
}

func (s *Server) createContact(w http.ResponseWriter, r *http.Request) {
	var in contactInput
	if err := decode(r, &in); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := in.normalize(); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	st := s.Store
	st.mu.Lock()
	defer st.mu.Unlock()
	if s.emailTaken(in.Email, "") {
		writeErr(w, http.StatusConflict, "a contact with that email already exists")
		return
	}
	c := Contact{ID: newID(), Email: in.Email, Name: in.Name, Tags: in.Tags, Attributes: in.Attributes, Unsubscribed: in.Unsubscribed != nil && *in.Unsubscribed, CreatedAt: time.Now().UTC()}
	st.s.Contacts[c.ID] = c
	s.saved(w, 201, c)
}

func (s *Server) listContacts(w http.ResponseWriter, r *http.Request) {
	st := s.Store
	st.mu.Lock()
	defer st.mu.Unlock()
	tag := strings.ToLower(r.URL.Query().Get("tag"))
	out := []Contact{}
	for _, c := range sortedValues(st.s.Contacts, func(a, b Contact) bool { return a.Email < b.Email }) {
		if tag == "" || (Segment{Tags: []string{tag}}).matches(c) {
			out = append(out, c)
		}
	}
	writeJSON(w, 200, map[string]any{"contacts": out})
}

func (s *Server) getContact(w http.ResponseWriter, r *http.Request) {
	s.Store.mu.Lock()
	defer s.Store.mu.Unlock()
	if c, ok := s.Store.s.Contacts[r.PathValue("id")]; ok {
		writeJSON(w, 200, c)
		return
	}
	writeErr(w, 404, "contact not found")
}

func (s *Server) updateContact(w http.ResponseWriter, r *http.Request) {
	var in contactInput
	if err := decode(r, &in); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := in.normalize(); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	st := s.Store
	st.mu.Lock()
	defer st.mu.Unlock()
	c, ok := st.s.Contacts[r.PathValue("id")]
	if !ok {
		writeErr(w, 404, "contact not found")
		return
	}
	if s.emailTaken(in.Email, c.ID) {
		writeErr(w, http.StatusConflict, "a contact with that email already exists")
		return
	}
	c.Email, c.Name, c.Tags, c.Attributes = in.Email, in.Name, in.Tags, in.Attributes
	if in.Unsubscribed != nil {
		c.Unsubscribed = *in.Unsubscribed
	}
	st.s.Contacts[c.ID] = c
	s.saved(w, 200, c)
}

func (s *Server) deleteContact(w http.ResponseWriter, r *http.Request) {
	s.deleteFrom(w, r, s.Store.s.Contacts, "contact")
}

// ---- segments ----

func (s *Server) putSegment(w http.ResponseWriter, r *http.Request) {
	var in Segment
	if err := decode(r, &in); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if strings.TrimSpace(in.Name) == "" {
		writeErr(w, 400, "name is required")
		return
	}
	if in.Match == "" {
		in.Match = "any"
	}
	if in.Match != "any" && in.Match != "all" {
		writeErr(w, 400, `match must be "any" or "all"`)
		return
	}
	if in.Tags == nil {
		in.Tags = []string{}
	}
	st := s.Store
	st.mu.Lock()
	defer st.mu.Unlock()
	code := 201
	if id := r.PathValue("id"); id != "" {
		if _, ok := st.s.Segments[id]; !ok {
			writeErr(w, 404, "segment not found")
			return
		}
		in.ID, code = id, 200
	} else {
		in.ID = newID()
	}
	st.s.Segments[in.ID] = in
	s.saved(w, code, in)
}

func (s *Server) listSegments(w http.ResponseWriter, r *http.Request) {
	s.Store.mu.Lock()
	defer s.Store.mu.Unlock()
	type view struct {
		Segment
		Contacts int `json:"contacts"`
	}
	out := []view{}
	for _, seg := range sortedValues(s.Store.s.Segments, func(a, b Segment) bool { return a.Name < b.Name }) {
		out = append(out, view{seg, len(s.Store.members(&seg))})
	}
	writeJSON(w, 200, map[string]any{"segments": out})
}

func (s *Server) getSegment(w http.ResponseWriter, r *http.Request) {
	s.Store.mu.Lock()
	defer s.Store.mu.Unlock()
	if seg, ok := s.Store.s.Segments[r.PathValue("id")]; ok {
		writeJSON(w, 200, seg)
		return
	}
	writeErr(w, 404, "segment not found")
}

func (s *Server) deleteSegment(w http.ResponseWriter, r *http.Request) {
	s.deleteFrom(w, r, s.Store.s.Segments, "segment")
}

func (s *Server) segmentContacts(w http.ResponseWriter, r *http.Request) {
	s.Store.mu.Lock()
	defer s.Store.mu.Unlock()
	seg, ok := s.Store.s.Segments[r.PathValue("id")]
	if !ok {
		writeErr(w, 404, "segment not found")
		return
	}
	writeJSON(w, 200, map[string]any{"contacts": s.Store.members(&seg)})
}

// ---- templates ----

func (s *Server) putTemplate(w http.ResponseWriter, r *http.Request) {
	var in Template
	if err := decode(r, &in); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if strings.TrimSpace(in.Name) == "" || strings.TrimSpace(in.Subject) == "" || (in.Text == "" && in.HTML == "") {
		writeErr(w, 400, "name, subject and text or html are required")
		return
	}
	st := s.Store
	st.mu.Lock()
	defer st.mu.Unlock()
	code := 201
	if id := r.PathValue("id"); id != "" {
		if _, ok := st.s.Templates[id]; !ok {
			writeErr(w, 404, "template not found")
			return
		}
		in.ID, code = id, 200
	} else {
		in.ID = newID()
	}
	st.s.Templates[in.ID] = in
	s.saved(w, code, in)
}

func (s *Server) listTemplates(w http.ResponseWriter, r *http.Request) {
	s.Store.mu.Lock()
	defer s.Store.mu.Unlock()
	writeJSON(w, 200, map[string]any{"templates": sortedValues(s.Store.s.Templates, func(a, b Template) bool { return a.Name < b.Name })})
}

func (s *Server) getTemplate(w http.ResponseWriter, r *http.Request) {
	s.Store.mu.Lock()
	defer s.Store.mu.Unlock()
	if t, ok := s.Store.s.Templates[r.PathValue("id")]; ok {
		writeJSON(w, 200, t)
		return
	}
	writeErr(w, 404, "template not found")
}

func (s *Server) deleteTemplate(w http.ResponseWriter, r *http.Request) {
	s.deleteFrom(w, r, s.Store.s.Templates, "template")
}

func (s *Server) previewTemplate(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Vars map[string]string `json:"vars"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	s.Store.mu.Lock()
	t, ok := s.Store.s.Templates[r.PathValue("id")]
	s.Store.mu.Unlock()
	if !ok {
		writeErr(w, 404, "template not found")
		return
	}
	writeJSON(w, 200, map[string]string{
		"subject": oneLine(render(t.Subject, in.Vars, false)),
		"text":    render(t.Text, in.Vars, false),
		"html":    render(t.HTML, in.Vars, true),
	})
}

// ---- campaigns ----

func (s *Server) createCampaign(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name       string `json:"name"`
		TemplateID string `json:"template_id"`
		SegmentID  string `json:"segment_id"`
		From       string `json:"from"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if strings.TrimSpace(in.Name) == "" {
		writeErr(w, 400, "name is required")
		return
	}
	if in.From != "" {
		if _, err := mail.ParseAddress(in.From); err != nil {
			writeErr(w, 400, "from is not a valid address")
			return
		}
	}
	st := s.Store
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, ok := st.s.Templates[in.TemplateID]; !ok {
		writeErr(w, 400, "template_id does not exist")
		return
	}
	if _, ok := st.s.Segments[in.SegmentID]; in.SegmentID != "" && !ok {
		writeErr(w, 400, "segment_id does not exist")
		return
	}
	c := Campaign{ID: newID(), Name: in.Name, TemplateID: in.TemplateID, SegmentID: in.SegmentID, From: in.From, Status: "draft", CreatedAt: time.Now().UTC()}
	st.s.Campaigns[c.ID] = c
	s.saved(w, 201, c)
}

func (s *Server) listCampaigns(w http.ResponseWriter, r *http.Request) {
	s.Store.mu.Lock()
	defer s.Store.mu.Unlock()
	writeJSON(w, 200, map[string]any{"campaigns": sortedValues(s.Store.s.Campaigns, func(a, b Campaign) bool { return a.CreatedAt.After(b.CreatedAt) })})
}

func (s *Server) getCampaign(w http.ResponseWriter, r *http.Request) {
	s.Store.mu.Lock()
	defer s.Store.mu.Unlock()
	if c, ok := s.Store.s.Campaigns[r.PathValue("id")]; ok {
		writeJSON(w, 200, c)
		return
	}
	writeErr(w, 404, "campaign not found")
}

func (s *Server) sendCampaign(w http.ResponseWriter, r *http.Request) {
	if s.Sender == nil {
		writeErr(w, http.StatusServiceUnavailable, "SMTP is not configured (set KEPT_SMTP_HOST)")
		return
	}
	st := s.Store
	st.mu.Lock()
	defer st.mu.Unlock()
	c, ok := st.s.Campaigns[r.PathValue("id")]
	if !ok {
		writeErr(w, 404, "campaign not found")
		return
	}
	if c.Status != "draft" {
		writeErr(w, http.StatusConflict, "campaign was already sent or is sending")
		return
	}
	t, ok := st.s.Templates[c.TemplateID]
	if !ok {
		writeErr(w, http.StatusConflict, "campaign template was deleted")
		return
	}
	var seg *Segment
	if c.SegmentID != "" {
		sg, ok := st.s.Segments[c.SegmentID]
		if !ok {
			writeErr(w, http.StatusConflict, "campaign segment was deleted")
			return
		}
		seg = &sg
	}
	from := c.From
	if from == "" {
		from = s.From
	}
	if from == "" {
		writeErr(w, 400, "no from address: set KEPT_SMTP_FROM or the campaign's from")
		return
	}
	recipients := st.members(seg)
	now := time.Now().UTC()
	draft := c
	c.Status, c.Total, c.StartedAt = "sending", len(recipients), &now
	st.s.Campaigns[c.ID] = c
	if err := st.save(); err != nil {
		st.s.Campaigns[c.ID] = draft // nothing was sent, so it can be tried again
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, c)
	go s.run(c.ID, from, t, recipients)
}

// run delivers a campaign at no more than s.Rate messages per second.
func (s *Server) run(campaignID, from string, t Template, recipients []Contact) {
	st := s.Store
	var tick <-chan time.Time
	if s.Rate > 0 {
		tk := time.NewTicker(time.Duration(float64(time.Second) / s.Rate))
		defer tk.Stop()
		tick = tk.C
	}
	for i, rc := range recipients {
		if i > 0 && tick != nil {
			<-tick
		}
		st.mu.Lock()
		cur, exists := st.s.Contacts[rc.ID]
		st.mu.Unlock()
		e := LogEntry{CampaignID: campaignID, ContactID: rc.ID, Email: rc.Email}
		if !exists || cur.Unsubscribed {
			e.Status = "skipped"
			e.Error = "unsubscribed or deleted before send"
		} else {
			unsub := s.PublicURL + "/unsubscribe/" + unsubToken(st.s.UnsubSecret, cur.ID)
			vars := contactVars(cur, unsub)
			msg := Message{From: from, To: cur.Email, Subject: render(t.Subject, vars, false),
				Text: render(t.Text, vars, false), HTML: render(t.HTML, vars, true), UnsubscribeURL: unsub}
			raw, err := msg.Bytes()
			if err == nil {
				err = s.Sender.Send(from, cur.Email, raw)
			}
			if err != nil {
				e.Status, e.Error = "failed", err.Error()
			} else {
				e.Status = "sent"
			}
		}
		e.At = time.Now().UTC()
		st.mu.Lock()
		c := st.s.Campaigns[campaignID]
		switch e.Status {
		case "sent":
			c.Sent++
		case "failed":
			c.Failed++
		default:
			c.Skipped++
		}
		st.s.Campaigns[campaignID] = c
		st.addLog(e)
		if i%50 == 49 {
			if err := st.save(); err != nil {
				log.Printf("save: %v", err)
			}
		}
		st.mu.Unlock()
	}
	st.mu.Lock()
	c := st.s.Campaigns[campaignID]
	done := time.Now().UTC()
	c.Status, c.FinishedAt = "sent", &done
	st.s.Campaigns[campaignID] = c
	if err := st.save(); err != nil {
		log.Printf("save: %v", err)
	}
	st.mu.Unlock()
}

func (s *Server) getLog(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, err := strconv.Atoi(q.Get("limit"))
	if err != nil || limit <= 0 || limit > 1000 {
		limit = 100
	}
	s.Store.mu.Lock()
	defer s.Store.mu.Unlock()
	out := []LogEntry{}
	l := s.Store.s.Log
	for i := len(l) - 1; i >= 0 && len(out) < limit; i-- {
		if (q.Get("campaign_id") == "" || l[i].CampaignID == q.Get("campaign_id")) &&
			(q.Get("status") == "" || l[i].Status == q.Get("status")) {
			out = append(out, l[i])
		}
	}
	writeJSON(w, 200, map[string]any{"log": out})
}

// unsubscribe handles the link in every email. GET only shows a page with a
// button, because mail scanners and link previews open every link they see.
// POST unsubscribes: from that button it answers with a page, and for mail
// clients' one-click requests (RFC 8058) with JSON.
func (s *Server) unsubscribe(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	fromPage := r.Method == http.MethodPost && r.PostFormValue("confirm") == "1"
	st := s.Store
	st.mu.Lock()
	defer st.mu.Unlock()
	id, ok := parseUnsubToken(st.s.UnsubSecret, r.PathValue("token"))
	c, exists := st.s.Contacts[id]
	if !ok || !exists {
		writeErr(w, 404, "invalid or expired unsubscribe link")
		return
	}
	if r.Method == http.MethodPost && !c.Unsubscribed {
		c.Unsubscribed = true
		st.s.Contacts[id] = c
		if err := st.save(); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
	}
	if r.Method == http.MethodPost && !fromPage {
		writeJSON(w, 200, map[string]any{"unsubscribed": true, "email": c.Email})
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = unsubPage.Execute(w, c)
}

var unsubPage = template.Must(template.New("unsub").Parse(`<!doctype html>
<html lang="en">
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex">
<title>{{if .Unsubscribed}}Unsubscribed{{else}}Unsubscribe{{end}}</title>
<style>
  :root { color-scheme: light dark; }
  body { font: 1.0625rem/1.55 system-ui, sans-serif; max-width: 30rem; margin: 18vh auto; padding: 0 1.25rem; }
  h1 { font-size: 2rem; line-height: 1.1; letter-spacing: -0.03em; font-weight: 600; margin: 0 0 0.75rem; }
  button { font: 600 1rem system-ui, sans-serif; color: #fff; background: #1f55e0; border: 0; border-radius: 99px; padding: 0.85rem 1.5rem; cursor: pointer; }
</style>
{{if .Unsubscribed}}<h1>You're unsubscribed</h1>
<p>{{.Email}} has been unsubscribed. You will not receive further campaigns.</p>
{{else}}<h1>Unsubscribe?</h1>
<p>{{.Email}} will stop receiving these emails.</p>
<form method="post"><button name="confirm" value="1">Unsubscribe</button></form>
{{end}}</html>
`))

// ---- helpers ----

func deleteKey[T any](m map[string]T, id string) bool {
	if _, ok := m[id]; !ok {
		return false
	}
	delete(m, id)
	return true
}

func (s *Server) deleteFrom(w http.ResponseWriter, r *http.Request, m any, kind string) {
	s.Store.mu.Lock()
	defer s.Store.mu.Unlock()
	id := r.PathValue("id")
	var ok bool
	switch mm := m.(type) {
	case map[string]Contact:
		ok = deleteKey(mm, id)
	case map[string]Segment:
		ok = deleteKey(mm, id)
	case map[string]Template:
		ok = deleteKey(mm, id)
	}
	if !ok {
		writeErr(w, 404, kind+" not found")
		return
	}
	if err := s.Store.save(); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// saved persists the store (caller holds the lock) and writes v.
func (s *Server) saved(w http.ResponseWriter, code int, v any) {
	if err := s.Store.save(); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, code, v)
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errors.New("invalid JSON body: " + err.Error())
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
