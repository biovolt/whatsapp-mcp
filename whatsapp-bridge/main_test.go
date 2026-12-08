package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

func TestShouldForward(t *testing.T) {
	cases := []struct {
		jid     string
		watched bool
		want    bool
	}{
		{"27821234567@s.whatsapp.net", false, true},
		{"1234@lid", false, true},
		{"123-456@g.us", false, false},
		{"123-456@g.us", true, true},
	}
	for _, c := range cases {
		if got := shouldForward(c.jid, c.watched); got != c.want {
			t.Errorf("shouldForward(%q, %v) = %v, want %v", c.jid, c.watched, got, c.want)
		}
	}
}

func TestMessagesAfter(t *testing.T) {
	// NewMessageStore uses the relative "store" dir, so run inside a temp dir.
	t.Chdir(t.TempDir())
	store, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.db.Close()

	t1 := time.Date(2026, 10, 18, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	t3 := t2.Add(time.Minute)
	direct := "27821234567@s.whatsapp.net"
	group := "123-456@g.us"
	for _, c := range []struct{ jid, name string }{{direct, "Anna"}, {group, "Group"}} {
		if _, err := store.db.Exec("INSERT INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)", c.jid, c.name, t3); err != nil {
			t.Fatal(err)
		}
	}
	add := func(id, jid, content string, ts time.Time, fromMe bool) {
		t.Helper()
		if err := store.StoreMessage(id, jid, "27821234567", content, ts, fromMe, "", "", "", nil, nil, nil, 0, "", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	add("m1", direct, "one", t1, false)
	add("m2", direct, "two", t2, true)
	add("m3", direct, "three", t3, false)
	add("g1", group, "group msg", t3, false)

	got, err := store.MessagesAfter(t1, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d messages, want 2: %+v", len(got), got)
	}
	if got[0].Message.ID != "m2" || got[1].Message.ID != "m3" {
		t.Errorf("wrong order/ids: %q, %q", got[0].Message.ID, got[1].Message.ID)
	}
	if got[0].Event != "message" || got[0].Chat.JID != direct || got[0].Chat.Name != "Anna" ||
		got[0].Message.Content != "two" || !got[0].Message.IsFromMe {
		t.Errorf("unexpected first payload: %+v", got[0])
	}

	got, err = store.MessagesAfter(t1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Message.ID != "m2" {
		t.Errorf("limit=1: got %+v, want only m2", got)
	}
}

func TestMessagesAfterMixedOffsets(t *testing.T) {
	t.Chdir(t.TempDir())
	store, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.db.Close()

	direct := "27821234567@s.whatsapp.net"
	if _, err := store.db.Exec("INSERT INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)", direct, "Anna", time.Now()); err != nil {
		t.Fatal(err)
	}
	plus2 := time.FixedZone("x", 2*3600)
	// Stored in +02:00: 11:30+02 = 09:30Z (before after), 12:30+02 = 10:30Z, 13:00+02 = 11:00Z.
	for _, m := range []struct {
		id string
		ts time.Time
	}{
		{"early", time.Date(2026, 10, 18, 11, 30, 0, 0, plus2)},
		{"b", time.Date(2026, 10, 18, 12, 30, 0, 0, plus2)},
		{"c", time.Date(2026, 10, 18, 13, 0, 0, 0, plus2)},
	} {
		if err := store.StoreMessage(m.id, direct, "27821234567", m.id, m.ts, false, "", "", "", nil, nil, nil, 0, "", "", ""); err != nil {
			t.Fatal(err)
		}
	}

	after := time.Date(2026, 10, 18, 10, 0, 0, 0, time.UTC)
	got, err := store.MessagesAfter(after, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Message.ID != "b" || got[1].Message.ID != "c" {
		t.Errorf("got %+v, want [b c]", got)
	}
}

func TestWebhookCarriesMessageTime(t *testing.T) {
	got := make(chan WebhookPayload, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p WebhookPayload
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Errorf("decode webhook body: %v", err)
		}
		got <- p
	}))
	defer srv.Close()
	t.Setenv("WHATSAPP_WEBHOOK_URL", srv.URL)

	sent := time.Date(2026, 10, 19, 6, 30, 0, 0, time.UTC)
	sendWebhookNotification("27820000000@s.whatsapp.net", "Anna", "M1", "27820000000", "hallo", false, "", "", sent, waLog.Noop)
	select {
	case p := <-got:
		if !p.Timestamp.Equal(sent) {
			t.Fatalf("timestamp = %v, want the message time %v", p.Timestamp, sent)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no webhook request")
	}
}

func TestPollVoteWebhook(t *testing.T) {
	store := newOutboxStore(t)
	got := make(chan map[string]any, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p map[string]any
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Errorf("decode webhook body: %v", err)
		}
		got <- p
	}))
	defer srv.Close()
	t.Setenv("WHATSAPP_WEBHOOK_URL", srv.URL)

	sendPollVoteWebhook(store, "27820000000@s.whatsapp.net", "Dina", "V1", "27820000000", false, PollVote{PollID: "P1", Selected: []string{"ab", "cd"}}, time.Now(), waLog.Noop)
	select {
	case p := <-got:
		msg := p["message"].(map[string]any)
		vote, _ := json.Marshal(msg["poll_vote"])
		if msg["id"] != "V1" || msg["content"] != "" || string(vote) != `{"poll_id":"P1","selected":["ab","cd"]}` {
			t.Fatalf("message = %v", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no webhook request")
	}
	outboxRuns.Wait()
	if n := pendingWebhooks(t, store); n != 0 {
		t.Fatalf("pending = %d after delivery, want 0", n)
	}
}

// newOutboxStore opens a message store in a fresh temp dir and fixes the outbox clock.
func newOutboxStore(t *testing.T) *MessageStore {
	t.Helper()
	t.Chdir(t.TempDir())
	store, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.db.Close() })
	return store
}

func votePayload(id, pollID string) WebhookPayload {
	p := WebhookPayload{Event: "message", Timestamp: time.Date(2026, 11, 24, 7, 30, 0, 0, time.UTC)}
	p.Chat.JID = "27820000000@s.whatsapp.net"
	p.Message.ID = id
	p.Message.Sender = "27820000000"
	p.Message.PollVote = &PollVote{PollID: pollID, Selected: []string{"ab"}}
	return p
}

func pendingWebhooks(t *testing.T, store *MessageStore) int {
	t.Helper()
	var n int
	if err := store.db.QueryRow("SELECT COUNT(*) FROM webhook_outbox WHERE delivered_at IS NULL").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func setOutboxClock(t *testing.T, now *time.Time) {
	t.Helper()
	webhookNow = func() time.Time { return *now }
	t.Cleanup(func() { webhookNow = time.Now })
}

func TestPollVoteCarriesThePhonesMillisecondTime(t *testing.T) {
	update := &waProto.PollUpdateMessage{
		PollCreationMessageKey: &waProto.MessageKey{ID: proto.String("P1")},
		SenderTimestampMS:      proto.Int64(1764169418412),
	}
	vote, _ := json.Marshal(pollVoteFrom(update, []string{"ab"}))
	if string(vote) != `{"poll_id":"P1","selected":["ab"],"sender_timestamp_ms":1764169418412}` {
		t.Fatalf("vote = %s", vote)
	}
	vote, _ = json.Marshal(pollVoteFrom(&waProto.PollUpdateMessage{PollCreationMessageKey: &waProto.MessageKey{ID: proto.String("P2")}}, []string{}))
	if string(vote) != `{"poll_id":"P2","selected":[]}` {
		t.Fatalf("vote without a phone time = %s", vote)
	}
}

func TestVoteOutboxRetriesUntilAccepted(t *testing.T) {
	store := newOutboxStore(t)
	now := time.Date(2026, 11, 24, 7, 30, 0, 0, time.UTC)
	setOutboxClock(t, &now)
	var calls, status int32 = 0, http.StatusInternalServerError
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(int(atomic.LoadInt32(&status)))
	}))
	defer srv.Close()
	t.Setenv("WHATSAPP_WEBHOOK_URL", srv.URL)

	if err := store.EnqueueWebhook(votePayload("V1", "P1")); err != nil {
		t.Fatal(err)
	}
	deliverWebhooks(store, waLog.Noop)
	if calls != 1 || pendingWebhooks(t, store) != 1 {
		t.Fatalf("after a 500: calls=%d pending=%d, want 1 and 1 (kept for a retry)", calls, pendingWebhooks(t, store))
	}
	deliverWebhooks(store, waLog.Noop)
	if calls != 1 {
		t.Fatalf("retried before its wait: calls=%d", calls)
	}
	now = now.Add(2 * time.Minute)
	atomic.StoreInt32(&status, http.StatusOK)
	deliverWebhooks(store, waLog.Noop)
	if calls != 2 || pendingWebhooks(t, store) != 0 {
		t.Fatalf("after the wait: calls=%d pending=%d, want 2 and 0", calls, pendingWebhooks(t, store))
	}
	deliverWebhooks(store, waLog.Noop)
	if calls != 2 {
		t.Fatalf("delivered twice: calls=%d", calls)
	}
}

func TestRefusedVoteDoesNotHoldBackOthers(t *testing.T) {
	store := newOutboxStore(t)
	now := time.Date(2026, 11, 24, 7, 30, 0, 0, time.UTC)
	setOutboxClock(t, &now)
	got := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p WebhookPayload
		json.NewDecoder(r.Body).Decode(&p)
		got <- p.Message.ID
		if p.Message.ID == "V1" {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer srv.Close()
	t.Setenv("WHATSAPP_WEBHOOK_URL", srv.URL)
	// deliverWebhooks posts before it returns, so a post that did not happen reads as "" (no hang).
	next := func() string {
		select {
		case id := <-got:
			return id
		default:
			return ""
		}
	}

	for _, id := range []string{"V1", "V2"} {
		if err := store.EnqueueWebhook(votePayload(id, "P1")); err != nil {
			t.Fatal(err)
		}
	}
	deliverWebhooks(store, waLog.Noop)
	if a, b := next(), next(); a != "V1" || b != "V2" {
		t.Fatalf("posted %s, %s; want V1 then V2", a, b)
	}
	if n := pendingWebhooks(t, store); n != 1 {
		t.Fatalf("pending = %d, want 1 (only the refused V1)", n)
	}
	now = now.Add(5 * time.Second)
	if err := store.EnqueueWebhook(votePayload("V3", "P1")); err != nil {
		t.Fatal(err)
	}
	deliverWebhooks(store, waLog.Noop)
	if id := next(); id != "V3" {
		t.Fatalf("posted %s, want V3 while V1 waits for its retry", id)
	}
}

func TestUnreachableWebhookEndsThePass(t *testing.T) {
	store := newOutboxStore(t)
	now := time.Date(2026, 11, 24, 7, 30, 0, 0, time.UTC)
	setOutboxClock(t, &now)
	t.Setenv("WHATSAPP_WEBHOOK_URL", "http://127.0.0.1:1/down")
	for _, id := range []string{"V1", "V2"} {
		if err := store.EnqueueWebhook(votePayload(id, "P1")); err != nil {
			t.Fatal(err)
		}
	}
	deliverWebhooks(store, waLog.Noop)
	var tried int
	if err := store.db.QueryRow("SELECT COUNT(*) FROM webhook_outbox WHERE attempts > 0").Scan(&tried); err != nil {
		t.Fatal(err)
	}
	if tried != 1 {
		t.Fatalf("tried %d rows, want 1: a receiver that does not answer ends the pass", tried)
	}
}

func TestOutboxStats(t *testing.T) {
	store := newOutboxStore(t)
	now := time.Date(2026, 11, 24, 7, 30, 0, 0, time.UTC)
	setOutboxClock(t, &now)
	if n, oldest, err := store.OutboxStats(); err != nil || n != 0 || oldest != nil {
		t.Fatalf("empty outbox: %d, %v, %v", n, oldest, err)
	}
	t.Setenv("WHATSAPP_WEBHOOK_URL", "http://127.0.0.1:1/down")
	store.EnqueueWebhook(votePayload("V1", "P1"))
	now = now.Add(time.Minute)
	store.EnqueueWebhook(votePayload("V2", "P1"))
	n, oldest, err := store.OutboxStats()
	if err != nil || n != 2 || oldest == nil || !oldest.Equal(time.Date(2026, 11, 24, 7, 30, 0, 0, time.UTC)) {
		t.Fatalf("stats = %d, %v, %v; want 2 waiting since 07:30", n, oldest, err)
	}
	store.db.Close()
	if _, _, err := store.OutboxStats(); err == nil {
		t.Fatal("a store that cannot be read gave no error")
	}
}

func TestOutboxBackoff(t *testing.T) {
	want := map[int]time.Duration{1: time.Minute, 2: 5 * time.Minute, 3: 15 * time.Minute, 4: time.Hour, 20: time.Hour}
	for attempts, d := range want {
		if got := outboxBackoff(attempts); got != d {
			t.Errorf("outboxBackoff(%d) = %s, want %s", attempts, got, d)
		}
	}
}

func TestRedirectIsNotDelivery(t *testing.T) {
	store := newOutboxStore(t)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer srv.Close()
	t.Setenv("WHATSAPP_WEBHOOK_URL", srv.URL)
	if err := store.EnqueueWebhook(votePayload("V1", "P1")); err != nil {
		t.Fatal(err)
	}
	deliverWebhooks(store, waLog.Noop)
	if pendingWebhooks(t, store) != 1 {
		t.Fatal("a redirect counted as delivered")
	}
}

func TestVoteOutboxSurvivesRestart(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("WHATSAPP_WEBHOOK_URL", "http://127.0.0.1:1/unused")
	store, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.EnqueueWebhook(votePayload("V1", "P9")); err != nil {
		t.Fatal(err)
	}
	store.db.Close()

	store, err = NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.db.Close()
	got := make(chan WebhookPayload, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p WebhookPayload
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Errorf("decode webhook body: %v", err)
		}
		got <- p
	}))
	defer srv.Close()
	t.Setenv("WHATSAPP_WEBHOOK_URL", srv.URL)
	deliverWebhooks(store, waLog.Noop)
	select {
	case p := <-got:
		if p.Message.PollVote == nil || p.Message.PollVote.PollID != "P9" {
			t.Fatalf("payload = %+v", p.Message)
		}
	default:
		t.Fatal("the vote stored before the restart was not delivered")
	}
}

func TestDeliveredWebhooksArePruned(t *testing.T) {
	store := newOutboxStore(t)
	now := time.Date(2026, 11, 24, 7, 30, 0, 0, time.UTC)
	setOutboxClock(t, &now)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	t.Setenv("WHATSAPP_WEBHOOK_URL", srv.URL)
	if err := store.EnqueueWebhook(votePayload("V1", "P1")); err != nil {
		t.Fatal(err)
	}
	deliverWebhooks(store, waLog.Noop)
	now = now.Add(10 * 24 * time.Hour)
	if err := store.EnqueueWebhook(votePayload("V2", "P1")); err != nil {
		t.Fatal(err)
	}
	deliverWebhooks(store, waLog.Noop)
	t.Setenv("WHATSAPP_WEBHOOK_URL", "http://127.0.0.1:1/down")
	if err := store.EnqueueWebhook(votePayload("V3", "P1")); err != nil {
		t.Fatal(err)
	}
	now = now.Add(5 * 24 * time.Hour)
	deliverWebhooks(store, waLog.Noop)
	var ids []string
	rows, err := store.db.Query("SELECT payload FROM webhook_outbox ORDER BY seq")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var body string
		var p WebhookPayload
		if err := rows.Scan(&body); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(body), &p); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, p.Message.ID)
	}
	rows.Close()
	if strings.Join(ids, ",") != "V2,V3" {
		t.Fatalf("rows = %v, want V1 (delivered 15 days ago) gone, V2 (delivered 5 days ago) and V3 (undelivered) kept", ids)
	}
}

func TestNoSecretHeaderWithoutSecret(t *testing.T) {
	store := newOutboxStore(t)
	headers := make(chan []string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Values("X-Webhook-Secret")
	}))
	defer srv.Close()
	t.Setenv("WHATSAPP_WEBHOOK_URL", srv.URL)
	t.Setenv("WHATSAPP_WEBHOOK_SECRET", "")
	if err := store.EnqueueWebhook(votePayload("V1", "P1")); err != nil {
		t.Fatal(err)
	}
	deliverWebhooks(store, waLog.Noop)
	if h := <-headers; len(h) != 0 {
		t.Fatalf("X-Webhook-Secret = %v without a secret set", h)
	}
}

func TestWebhookSecretHeader(t *testing.T) {
	store := newOutboxStore(t)
	headers := make(chan string, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Get("X-Webhook-Secret")
	}))
	defer srv.Close()
	t.Setenv("WHATSAPP_WEBHOOK_URL", srv.URL)
	t.Setenv("WHATSAPP_WEBHOOK_SECRET", "s3cret")

	if err := store.EnqueueWebhook(votePayload("V1", "P1")); err != nil {
		t.Fatal(err)
	}
	deliverWebhooks(store, waLog.Noop)
	sendWebhookNotification("27820000000@s.whatsapp.net", "Anna", "M1", "27820000000", "hallo", false, "", "", time.Now(), waLog.Noop)
	for i := 0; i < 2; i++ {
		select {
		case h := <-headers:
			if h != "s3cret" {
				t.Fatalf("X-Webhook-Secret = %q", h)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no webhook request")
		}
	}
}

func TestWebhookWithoutVoteHasNoPollVote(t *testing.T) {
	b, _ := json.Marshal(WebhookPayload{})
	if strings.Contains(string(b), "poll_vote") {
		t.Fatalf("payload = %s", b)
	}
}

func TestValidatePoll(t *testing.T) {
	ok := SendPollRequest{Recipient: "27820000000", Name: "Klaar?", Options: []string{"1. A", "2. B"}}
	if msg := validatePoll(ok); msg != "" {
		t.Fatalf("valid poll refused: %s", msg)
	}
	bad := []SendPollRequest{
		{Name: "x", Options: []string{"a", "b"}},
		{Recipient: "1", Options: []string{"a", "b"}},
		{Recipient: "1", Name: "x", Options: []string{"a"}},
		{Recipient: "1", Name: "x", Options: []string{"a", "a"}},
		{Recipient: "1", Name: "x", Options: []string{"a", ""}},
		{Recipient: "1", Name: "x", Options: []string{"a", "b"}, SelectableCount: 3},
	}
	for _, req := range bad {
		if validatePoll(req) == "" {
			t.Errorf("accepted %+v", req)
		}
	}
}

func postCheckNumber(h http.HandlerFunc, method, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(method, "/api/check-number", strings.NewReader(body)))
	return rec
}

func TestCheckNumberHandler(t *testing.T) {
	connected := func() bool { return true }
	var gotPhone string
	var calls int
	lookup := func(result bool, err error) func(context.Context, string) (bool, error) {
		return func(ctx context.Context, phone string) (bool, error) {
			calls++
			gotPhone = phone
			if _, ok := ctx.Deadline(); !ok {
				t.Error("lookup context has no deadline")
			}
			return result, err
		}
	}
	cases := []struct {
		name      string
		connected func() bool
		lookup    func(context.Context, string) (bool, error)
		method    string
		body      string
		status    int
		want      string
		wantCalls int
	}{
		{"wrong method", connected, lookup(true, nil), http.MethodGet, "", 405, "", 0},
		{"empty phone", connected, lookup(true, nil), http.MethodPost, `{"phone":""}`, 400, `{"error":"invalid_phone"}`, 0},
		{"plus sign", connected, lookup(true, nil), http.MethodPost, `{"phone":"+27821234567"}`, 400, `{"error":"invalid_phone"}`, 0},
		{"too short", connected, lookup(true, nil), http.MethodPost, `{"phone":"123456"}`, 400, `{"error":"invalid_phone"}`, 0},
		{"too long", connected, lookup(true, nil), http.MethodPost, `{"phone":"1234567890123456"}`, 400, `{"error":"invalid_phone"}`, 0},
		{"bad json", connected, lookup(true, nil), http.MethodPost, `nope`, 400, `{"error":"invalid_phone"}`, 0},
		{"not connected", func() bool { return false }, lookup(true, nil), http.MethodPost, `{"phone":"27821234567"}`, 503, `{"error":"not_connected"}`, 0},
		{"on whatsapp", connected, lookup(true, nil), http.MethodPost, `{"phone":"27821234567"}`, 200, `{"on_whatsapp":true}`, 1},
		{"not on whatsapp", connected, lookup(false, nil), http.MethodPost, `{"phone":"27821234567"}`, 200, `{"on_whatsapp":false}`, 1},
		{"lookup error", connected, lookup(false, errors.New("boom")), http.MethodPost, `{"phone":"27821234567"}`, 502, `{"error":"lookup_failed"}`, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			calls, gotPhone = 0, ""
			rec := postCheckNumber(checkNumberHandler(c.connected, c.lookup), c.method, c.body)
			if rec.Code != c.status {
				t.Fatalf("status %d, want %d", rec.Code, c.status)
			}
			if c.want != "" {
				if got := strings.TrimSpace(rec.Body.String()); got != c.want {
					t.Fatalf("body %s, want %s", got, c.want)
				}
				if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
					t.Fatalf("content type %q", ct)
				}
			}
			if calls != c.wantCalls {
				t.Fatalf("lookup calls %d, want %d", calls, c.wantCalls)
			}
			if c.wantCalls == 1 && gotPhone != "27821234567" {
				t.Fatalf("lookup phone %q", gotPhone)
			}
		})
	}
}

func TestLookupOnWhatsAppSendsPlusPrefixedNumber(t *testing.T) {
	var got []string
	query := func(ctx context.Context, phones []string) ([]types.IsOnWhatsAppResponse, error) {
		got = phones
		return []types.IsOnWhatsAppResponse{{IsIn: true}}, nil
	}
	if on, err := lookupOnWhatsApp(context.Background(), "27821234567", query); err != nil || !on {
		t.Fatalf("got %v, %v", on, err)
	}
	if len(got) != 1 || got[0] != "+27821234567" {
		t.Fatalf("query phones %v, want [+27821234567]", got)
	}
}

func TestLookupOnWhatsAppResults(t *testing.T) {
	reply := func(res []types.IsOnWhatsAppResponse, err error) func(context.Context, []string) ([]types.IsOnWhatsAppResponse, error) {
		return func(context.Context, []string) ([]types.IsOnWhatsAppResponse, error) { return res, err }
	}
	cases := []struct {
		name    string
		query   func(context.Context, []string) ([]types.IsOnWhatsAppResponse, error)
		want    bool
		wantErr bool
	}{
		{"in", reply([]types.IsOnWhatsAppResponse{{IsIn: true}}, nil), true, false},
		{"out", reply([]types.IsOnWhatsAppResponse{{IsIn: false}}, nil), false, false},
		{"no entry", reply(nil, nil), false, true},
		{"error", reply(nil, errors.New("boom")), false, true},
	}
	for _, c := range cases {
		on, err := lookupOnWhatsApp(context.Background(), "27821234567", c.query)
		if on != c.want || (err != nil) != c.wantErr {
			t.Errorf("%s: got %v, %v", c.name, on, err)
		}
	}
}

// setQRState sets the global pairing state for one test and restores it after.
func setQRState(t *testing.T, code string, authenticated bool) {
	t.Helper()
	authMutex.Lock()
	oldCode, oldAuth := currentQRCode, isAuthenticated
	currentQRCode, isAuthenticated = code, authenticated
	authMutex.Unlock()
	t.Cleanup(func() {
		authMutex.Lock()
		currentQRCode, isAuthenticated = oldCode, oldAuth
		authMutex.Unlock()
	})
}

func qrState() (string, bool) {
	authMutex.RLock()
	defer authMutex.RUnlock()
	return currentQRCode, isAuthenticated
}

// startQRLoop runs runQRLoop on ch and returns a channel with its result.
func startQRLoop(ch <-chan whatsmeow.QRChannelItem) <-chan bool {
	done := make(chan bool, 1)
	go func() { done <- runQRLoop(ch) }()
	return done
}

func waitForCode(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if code, _ := qrState(); code == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	code, _ := qrState()
	t.Fatalf("code on /qr = %q, want %q", code, want)
}

func loopResult(t *testing.T, done <-chan bool) bool {
	t.Helper()
	select {
	case linked := <-done:
		return linked
	case <-time.After(2 * time.Second):
		t.Fatal("QR loop did not end after the channel closed")
		return false
	}
}

// When the pairing channel ends without a link (codes ran out, or an error),
// the code on /qr is dead: the loop must clear it and report "not linked",
// so main exits and systemd restarts the bridge with fresh codes.
func TestQRLoopClearsTheCodeWhenPairingEndsWithoutALink(t *testing.T) {
	endings := []whatsmeow.QRChannelItem{
		whatsmeow.QRChannelTimeout,
		whatsmeow.QRChannelErrUnexpectedEvent,
		whatsmeow.QRChannelClientOutdated,
		{Event: whatsmeow.QRChannelEventError, Error: errors.New("pair failed")},
	}
	for _, end := range endings {
		t.Run(end.Event, func(t *testing.T) {
			setQRState(t, "", false)
			ch := make(chan whatsmeow.QRChannelItem, 2)
			done := startQRLoop(ch)

			ch <- whatsmeow.QRChannelItem{Event: whatsmeow.QRChannelEventCode, Code: "2@first"}
			waitForCode(t, "2@first")

			ch <- end
			close(ch) // whatsmeow closes the channel right after a final event
			if loopResult(t, done) {
				t.Error("loop reported a link, want none")
			}
			if code, auth := qrState(); code != "" || auth {
				t.Errorf("after %q: code %q, authenticated %v; want no code, not authenticated", end.Event, code, auth)
			}
		})
	}
}

func TestQRLoopSuccessLogsIn(t *testing.T) {
	setQRState(t, "", false)
	ch := make(chan whatsmeow.QRChannelItem, 2)
	ch <- whatsmeow.QRChannelItem{Event: whatsmeow.QRChannelEventCode, Code: "2@first"}
	ch <- whatsmeow.QRChannelSuccess
	close(ch)
	if !loopResult(t, startQRLoop(ch)) {
		t.Error("loop reported no link after success")
	}
	if code, auth := qrState(); code != "" || !auth {
		t.Errorf("code %q, authenticated %v; want no code, authenticated", code, auth)
	}
}

func getQRPage(t *testing.T) string {
	t.Helper()
	rec := httptest.NewRecorder()
	serveQRPage(rec, httptest.NewRequest(http.MethodGet, "/qr", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	return rec.Body.String()
}

func TestQRPageWithoutACodeWaitsAndReloadsEvery3s(t *testing.T) {
	setQRState(t, "", false)
	body := getQRPage(t)
	if strings.Contains(body, `id="qrcode"`) {
		t.Error("page shows a QR code while there is none")
	}
	if !strings.Contains(body, `<meta http-equiv="refresh" content="3">`) {
		t.Error("waiting page does not reload every 3 s")
	}
}

// Codes change every 20 s, so the page must reload well inside that.
func TestQRPageWithACodeReloadsEvery5s(t *testing.T) {
	setQRState(t, "2@live", false)
	body := getQRPage(t)
	if !strings.Contains(body, `const qrText = "2@live";`) {
		t.Error("page does not show the current code")
	}
	if !strings.Contains(body, "}, 5000);") {
		t.Error("QR page does not reload every 5 s")
	}
}

// whatsmeow sends LoggedOut first and deletes the device from the store just
// after. handleLoggedOut must mark the bridge logged out and only return
// (so main can exit and restart into the QR flow) once the device is gone.
func TestLoggedOutWaitsForTheDeviceToBeDeleted(t *testing.T) {
	setQRState(t, "", true)
	checks := 0
	deviceGone := func() bool {
		checks++
		if _, auth := qrState(); auth {
			t.Error("still authenticated while waiting for the device to be deleted")
		}
		return checks == 3
	}
	handleLoggedOut(waLog.Noop, deviceGone, 5*time.Second)
	if checks != 3 {
		t.Errorf("checked the store %d times, want it to wait until the 3rd check finds the device gone", checks)
	}
	if code, auth := qrState(); code != "" || auth {
		t.Errorf("code %q, authenticated %v; want no code, not authenticated", code, auth)
	}
}

func TestLoggedOutGivesUpWaitingAfterTheTimeout(t *testing.T) {
	setQRState(t, "", true)
	checks := 0
	start := time.Now()
	handleLoggedOut(waLog.Noop, func() bool { checks++; return false }, 300*time.Millisecond)
	if took := time.Since(start); took < 300*time.Millisecond || took > 2*time.Second {
		t.Errorf("returned after %v, want just after the 300ms timeout", took)
	}
	if checks < 2 {
		t.Errorf("checked the store %d times, want it to keep checking until the timeout", checks)
	}
}
