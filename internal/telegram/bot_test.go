package telegram

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"

	"github.com/trogers1052/trading-journal/internal/models"
)

// fakeTelegram returns an httptest.Server that answers every Telegram Bot API
// method with a generic success envelope. getMe returns a minimal valid User so
// NewBot / NewBotAPIWithClient succeeds; send-style methods return an ok=true
// Message. This lets us exercise the real Bot code paths (formatting, prompt
// state machine, callbacks) without a live Telegram connection.
func fakeTelegram(t *testing.T) (*httptest.Server, *sentRecorder) {
	t.Helper()
	rec := &sentRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		method := r.URL.Path
		w.Header().Set("Content-Type", "application/json")

		switch {
		case strings.HasSuffix(method, "/getMe"):
			w.Write([]byte(`{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"TestBot","username":"test_bot"}}`))
		case strings.HasSuffix(method, "/sendMessage"):
			rec.add(r.FormValue("text"))
			w.Write([]byte(`{"ok":true,"result":{"message_id":1,"date":0,"chat":{"id":1,"type":"private"},"text":"ok"}}`))
		default:
			// Generic success for anything else (e.g. getUpdates, stopPoll).
			w.Write([]byte(`{"ok":true,"result":{}}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

type sentRecorder struct {
	mu   sync.Mutex
	msgs []string
}

func (s *sentRecorder) add(m string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.msgs = append(s.msgs, m)
}

func (s *sentRecorder) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.msgs)
}

func (s *sentRecorder) last() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.msgs) == 0 {
		return ""
	}
	return s.msgs[len(s.msgs)-1]
}

// newTestBot wires a Bot to the fake Telegram server.
func newTestBot(t *testing.T) (*Bot, *sentRecorder) {
	t.Helper()
	srv, rec := fakeTelegram(t)
	b, err := NewBotWithClient("test-token", srv.URL+"/bot%s/%s", srv.Client(), 1)
	if err != nil {
		t.Fatalf("NewBotWithClient: %v", err)
	}
	return b, rec
}

func f64(v float64) *float64 { return &v }
func iptr(v int) *int        { return &v }
func sptr(v string) *string  { return &v }

func TestNewBotWithClient_Error(t *testing.T) {
	// getMe returns ok:false → NewBotAPIWithClient fails → constructor errors.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":false,"error_code":401,"description":"Unauthorized"}`))
	}))
	defer srv.Close()

	_, err := NewBotWithClient("bad", srv.URL+"/bot%s/%s", srv.Client(), 1)
	if err == nil {
		t.Fatal("expected error when getMe fails")
	}
}

func TestBot_SendNextQuestion_InvalidStep(t *testing.T) {
	// A step with no mapped question (StepComplete) should no-op without sending.
	b, rec := newTestBot(t)
	state := &models.JournalPromptState{CurrentStep: models.StepComplete}
	b.sendNextQuestion(state)
	if rec.count() != 0 {
		t.Fatalf("expected no message for unmapped step, got %d", rec.count())
	}
}

func TestBot_SendPositionSummary_LossPath(t *testing.T) {
	b, rec := newTestBot(t)
	pos := &models.Position{
		Symbol: "LOSS", EntryPrice: 100, ExitPrice: f64(80), Quantity: 3,
		RealizedPL: f64(-60), RealizedPLPct: f64(-20), HoldingDays: iptr(2),
	}
	b.sendPositionSummary(pos)
	if rec.count() == 0 {
		t.Fatal("expected loss summary sent")
	}
}

func TestBot_StartAndStop(t *testing.T) {
	b, _ := newTestBot(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := b.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	// Let the update-processing + cleanup goroutines spin up.
	time.Sleep(50 * time.Millisecond)
	b.Stop()
	// Give goroutines a moment to observe the cancelled context.
	time.Sleep(50 * time.Millisecond)
}

func TestBot_ProcessUpdates_FiltersOtherChat(t *testing.T) {
	b, rec := newTestBot(t)
	ctx, cancel := context.WithCancel(context.Background())
	b.ctx = ctx
	ch := make(chan tgbotapi.Update, 2)
	b.updates = ch

	done := make(chan struct{})
	go func() { b.processUpdates(); close(done) }()

	// Message from a different chat — must be ignored.
	ch <- tgbotapi.Update{Message: &tgbotapi.Message{Text: "/help", Chat: &tgbotapi.Chat{ID: 999}}}
	// Update with no message — must be skipped.
	ch <- tgbotapi.Update{}
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done

	if rec.count() != 0 {
		t.Fatalf("expected no replies for foreign/empty updates, got %d", rec.count())
	}
}

func TestBot_SendMessage(t *testing.T) {
	b, rec := newTestBot(t)
	b.SendMessage("hello world")
	if rec.count() != 1 || rec.last() != "hello world" {
		t.Fatalf("expected message sent, got %v", rec.msgs)
	}
}

func TestBot_SetJournalCompleteCallback(t *testing.T) {
	b, _ := newTestBot(t)
	called := false
	b.SetJournalCompleteCallback(func(*models.JournalEntry) error { called = true; return nil })
	if b.onJournalComplete == nil {
		t.Fatal("callback not set")
	}
	_ = b.onJournalComplete(&models.JournalEntry{})
	if !called {
		t.Fatal("callback not invoked")
	}
}

func TestBot_HasActivePrompt(t *testing.T) {
	b, _ := newTestBot(t)
	if b.HasActivePrompt() {
		t.Fatal("expected no active prompt initially")
	}
	b.activePrompts[1] = &models.JournalPromptState{PositionID: 1}
	if !b.HasActivePrompt() {
		t.Fatal("expected active prompt")
	}
}

func TestBot_StartJournalPrompt(t *testing.T) {
	b, rec := newTestBot(t)
	pos := &models.Position{
		ID:            7,
		Symbol:        "AAPL",
		EntryPrice:    100,
		ExitPrice:     f64(110),
		Quantity:      10,
		RealizedPL:    f64(98),
		RealizedPLPct: f64(9.8),
		HoldingDays:   iptr(5),
	}
	b.StartJournalPrompt(pos)

	if !b.HasActivePrompt() {
		t.Fatal("expected active prompt after StartJournalPrompt")
	}
	// summary + first question
	if rec.count() < 2 {
		t.Fatalf("expected at least 2 messages, got %d", rec.count())
	}

	// Calling again for same position is a no-op (already active)
	before := rec.count()
	b.StartJournalPrompt(pos)
	if rec.count() != before {
		t.Fatal("duplicate StartJournalPrompt should not re-send")
	}
}

// TestBot_StartJournalPrompt_LockNotHeldDuringIO verifies that StartJournalPrompt
// releases promptsMu before the readability sleep and the blocking Telegram
// sends. The state mutation (registering the active prompt) happens under the
// lock and is visible immediately, but a concurrent lock acquisition must not
// block for the ~500ms sleep + network duration.
func TestBot_StartJournalPrompt_LockNotHeldDuringIO(t *testing.T) {
	b, _ := newTestBot(t)
	pos := &models.Position{
		ID:            42,
		Symbol:        "MSFT",
		EntryPrice:    100,
		ExitPrice:     f64(105),
		Quantity:      10,
		RealizedPL:    f64(50),
		RealizedPLPct: f64(5),
		HoldingDays:   iptr(3),
	}

	done := make(chan struct{})
	go func() {
		b.StartJournalPrompt(pos)
		close(done)
	}()

	// The active prompt is registered under the lock and must become visible
	// well before StartJournalPrompt finishes its 500ms sleep + sends.
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		if b.HasActivePrompt() { // takes promptsMu.RLock — must not block on IO
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !b.HasActivePrompt() {
		t.Fatal("active prompt not visible while StartJournalPrompt is in its sleep/network phase — lock likely held across IO")
	}

	// A lock-taking call must return promptly even though StartJournalPrompt is
	// still sleeping/sending. If the lock were held across IO, this would block
	// until done closes (~500ms+).
	lockReturned := make(chan struct{})
	go func() {
		_ = b.HasActivePrompt()
		close(lockReturned)
	}()
	select {
	case <-lockReturned:
	case <-time.After(150 * time.Millisecond):
		t.Fatal("HasActivePrompt blocked — promptsMu is held across sleep/network IO")
	}

	<-done
}

func TestBot_FullJournalFlow(t *testing.T) {
	b, _ := newTestBot(t)

	var saved *models.JournalEntry
	b.SetJournalCompleteCallback(func(e *models.JournalEntry) error {
		saved = e
		return nil
	})

	pos := &models.Position{
		ID: 42, Symbol: "MSFT",
		EntryPrice: 200, ExitPrice: f64(220), Quantity: 5,
		RealizedPL: f64(100), RealizedPLPct: f64(10), HoldingDays: iptr(3),
	}
	b.StartJournalPrompt(pos)

	state := b.activePrompts[42]
	if state == nil {
		t.Fatal("no active state")
	}

	// Walk every step. The flow order matches models.Step* constants.
	responses := []string{
		"breakout setup", // entry_reasoning
		"target hit",     // exit_reasoning
		"patience",       // what_worked
		"sizing",         // what_didnt_work
		"trust the plan", // lessons_learned
		"calm",           // emotional_state
		"yes",            // would_repeat
		"5",              // rating
		"clean trade",    // notes
	}
	for _, r := range responses {
		st := b.activePrompts[42]
		if st == nil {
			t.Fatalf("prompt ended early before sending %q", r)
		}
		b.processResponse(42, st, r)
	}

	if saved == nil {
		t.Fatal("expected journal entry to be saved")
	}
	if saved.Symbol != "MSFT" || saved.Rating != 5 || !saved.WouldRepeat {
		t.Fatalf("unexpected saved entry: %+v", saved)
	}
	if saved.EntryReasoning != "breakout setup" || saved.Notes != "clean trade" {
		t.Fatalf("response fields not captured: %+v", saved)
	}
	if b.HasActivePrompt() {
		t.Fatal("prompt should be cleared after completion")
	}
}

func TestBot_ProcessResponse_InvalidRating(t *testing.T) {
	b, _ := newTestBot(t)
	state := &models.JournalPromptState{
		PositionID:  1,
		Symbol:      "X",
		CurrentStep: models.StepRating,
		Responses:   map[string]string{},
	}
	b.activePrompts[1] = state
	b.processResponse(1, state, "not-a-number")
	// Should NOT advance past rating on invalid input
	if state.CurrentStep != models.StepRating {
		t.Fatalf("step should remain at rating, got %d", state.CurrentStep)
	}
}

func TestBot_ProcessResponse_WouldRepeatNo(t *testing.T) {
	b, _ := newTestBot(t)
	state := &models.JournalPromptState{
		PositionID:  1,
		Symbol:      "X",
		CurrentStep: models.StepWouldRepeat,
		Responses:   map[string]string{},
	}
	b.activePrompts[1] = state
	b.processResponse(1, state, "no")
	if state.Responses["would_repeat"] != "false" {
		t.Fatalf("expected would_repeat false, got %q", state.Responses["would_repeat"])
	}
}

func TestBot_ProcessResponse_NotesSkip(t *testing.T) {
	b, _ := newTestBot(t)
	b.SetJournalCompleteCallback(func(*models.JournalEntry) error { return nil })
	state := &models.JournalPromptState{
		PositionID:  1,
		Symbol:      "X",
		CurrentStep: models.StepNotes,
		Responses:   map[string]string{"rating": "3"},
	}
	b.activePrompts[1] = state
	b.processResponse(1, state, "skip")
	if _, ok := state.Responses["notes"]; ok {
		t.Fatal("skip should not store notes")
	}
}

func TestBot_CompleteJournal_CallbackError(t *testing.T) {
	b, rec := newTestBot(t)
	b.SetJournalCompleteCallback(func(*models.JournalEntry) error {
		return errTest
	})
	state := &models.JournalPromptState{
		PositionID:  9,
		Symbol:      "ERR",
		CurrentStep: models.StepComplete,
		Responses:   map[string]string{"rating": "4", "would_repeat": "true"},
	}
	b.activePrompts[9] = state
	b.completeJournal(9, state)
	// An error message should have been sent
	if rec.count() == 0 {
		t.Fatal("expected an error message to be sent")
	}
	if _, ok := b.activePrompts[9]; ok {
		t.Fatal("prompt should be removed even on callback error")
	}
}

func TestBot_HandleCommand(t *testing.T) {
	cases := []string{"start", "help", "skip", "cancel", "unknown"}
	for _, cmd := range cases {
		t.Run(cmd, func(t *testing.T) {
			b, rec := newTestBot(t)
			msg := &tgbotapi.Message{
				Text: "/" + cmd,
				Entities: []tgbotapi.MessageEntity{
					{Type: "bot_command", Offset: 0, Length: len(cmd) + 1},
				},
				Chat: &tgbotapi.Chat{ID: 1},
			}
			b.handleCommand(msg)
			if rec.count() == 0 {
				t.Fatalf("expected a reply for /%s", cmd)
			}
		})
	}
}

func TestBot_HandleMessage_NoActivePrompt(t *testing.T) {
	b, rec := newTestBot(t)
	msg := &tgbotapi.Message{Text: "random text", Chat: &tgbotapi.Chat{ID: 1}}
	b.handleMessage(msg)
	if !strings.Contains(rec.last(), "No active journal prompt") {
		t.Fatalf("expected no-active-prompt reply, got %q", rec.last())
	}
}

func TestBot_HandleMessage_CommandRouted(t *testing.T) {
	b, rec := newTestBot(t)
	msg := &tgbotapi.Message{
		Text: "/help",
		Entities: []tgbotapi.MessageEntity{
			{Type: "bot_command", Offset: 0, Length: 5},
		},
		Chat: &tgbotapi.Chat{ID: 1},
	}
	b.handleMessage(msg)
	if rec.count() == 0 {
		t.Fatal("expected help reply")
	}
}

func TestBot_HandleMessage_WithActivePrompt(t *testing.T) {
	b, _ := newTestBot(t)
	state := &models.JournalPromptState{
		PositionID:  1,
		Symbol:      "X",
		CurrentStep: models.StepEntryReasoning,
		Responses:   map[string]string{},
	}
	b.activePrompts[1] = state
	msg := &tgbotapi.Message{Text: "my reasoning", Chat: &tgbotapi.Chat{ID: 1}}
	b.handleMessage(msg)
	if state.Responses["entry_reasoning"] != "my reasoning" {
		t.Fatalf("expected response captured, got %v", state.Responses)
	}
}

func TestBot_SkipCurrentPrompt(t *testing.T) {
	b, rec := newTestBot(t)
	// Nothing active
	b.skipCurrentPrompt()
	if !strings.Contains(rec.last(), "No active journal prompt") {
		t.Fatalf("expected no-prompt message, got %q", rec.last())
	}
	// With an active prompt
	b.activePrompts[3] = &models.JournalPromptState{PositionID: 3}
	b.skipCurrentPrompt()
	if len(b.activePrompts) != 0 {
		t.Fatal("expected prompt removed after skip")
	}
}

func TestBot_CancelCurrentPrompt(t *testing.T) {
	b, _ := newTestBot(t)
	b.activePrompts[5] = &models.JournalPromptState{PositionID: 5}
	b.cancelCurrentPrompt()
	if len(b.activePrompts) != 0 {
		t.Fatal("expected prompt removed after cancel")
	}
}

func TestBot_CleanupStalePrompts(t *testing.T) {
	b, _ := newTestBot(t)
	b.activePrompts[1] = &models.JournalPromptState{PositionID: 1, LastPromptAt: time.Now().Add(-48 * time.Hour)}
	b.activePrompts[2] = &models.JournalPromptState{PositionID: 2, LastPromptAt: time.Now()}
	b.cleanupStalePrompts()
	if _, ok := b.activePrompts[1]; ok {
		t.Fatal("stale prompt should be removed")
	}
	if _, ok := b.activePrompts[2]; !ok {
		t.Fatal("fresh prompt should remain")
	}
}

func TestBot_SendPositionClosedNotification(t *testing.T) {
	b, rec := newTestBot(t)
	b.SendPositionClosedNotification(&models.Position{
		Symbol: "AAPL", RealizedPL: f64(50), RealizedPLPct: f64(5),
	})
	if rec.count() == 0 {
		t.Fatal("expected notification sent")
	}
	// Loss path
	b.SendPositionClosedNotification(&models.Position{
		Symbol: "TSLA", RealizedPL: f64(-30), RealizedPLPct: f64(-3),
	})
	if rec.count() < 2 {
		t.Fatal("expected loss notification sent")
	}
}

func TestBot_SendPendingJournalsSummary(t *testing.T) {
	b, rec := newTestBot(t)

	// Empty case
	b.SendPendingJournalsSummary(nil)
	if !strings.Contains(rec.last(), "journaled") {
		t.Fatalf("expected all-journaled message, got %q", rec.last())
	}

	// Non-empty
	exit := time.Date(2026, 2, 20, 0, 0, 0, 0, time.UTC)
	positions := []*models.Position{
		{Symbol: "AAA", RealizedPL: f64(10), ExitDate: &exit},
		{Symbol: "BBB", RealizedPL: f64(-5), ExitDate: &exit},
	}
	b.SendPendingJournalsSummary(positions)
	if rec.count() < 2 {
		t.Fatal("expected pending summary sent")
	}
}

func TestBot_SendStats(t *testing.T) {
	b, rec := newTestBot(t)
	stats := map[string]interface{}{
		"total_positions":     10,
		"closed_positions":    8,
		"journaled_positions": 6,
		"pending_journals":    2,
		"win_rate":            62.5,
		"wins":                5,
		"losses":              3,
		"total_pl":            123.45,
		"avg_rating":          4.2,
	}
	b.SendStats(stats)
	if rec.count() == 0 {
		t.Fatal("expected stats message sent")
	}
}

func TestBot_SendPositionSummary_NilExitDate(t *testing.T) {
	// Exercise sendPositionSummary with no holding days set.
	b, rec := newTestBot(t)
	pos := &models.Position{
		Symbol: "NVDA", EntryPrice: 400, ExitPrice: f64(420), Quantity: 2,
		RealizedPL: f64(40), RealizedPLPct: f64(10),
	}
	b.sendPositionSummary(pos)
	if rec.count() == 0 {
		t.Fatal("expected summary sent")
	}
}

var errTest = &testError{"boom"}

type testError struct{ s string }

func (e *testError) Error() string { return e.s }

// Touch helper to keep sptr referenced if unused elsewhere.
var _ = sptr
