package tuitui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync/atomic"

	"github.com/chenhg5/cc-connect/core"
	"path/filepath"
	"strings"
	"testing"
)

func TestCrewStandaloneFileAcknowledgesBeforeQuestion(t *testing.T) {
	c := newTestCrew(t, filepath.Join(t.TempDir(), "crew.db"))
	p := &Platform{crew: c, allowFrom: "alice"}
	raw := []byte(`{"event_id":"attach-1","body":{"event":"single_chat","user_account":"alice","data":{"msgid":"m1","msg_type":"file","file":{"name":"example.h","url":"https://media.example.invalid/file"}}}}`)
	var f tuituiFrame
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if err := p.persistFrame(raw, &f); err != nil {
		t.Fatal(err)
	}
	var body string
	if err := c.db.QueryRow("SELECT body FROM outbox WHERE user='alice' AND card=0").Scan(&body); err != nil || !strings.Contains(body, "example.h") {
		t.Fatalf("expected receipt for standalone file: %q, %v", body, err)
	}
	job, err := c.claim()
	if err != nil || job != nil {
		t.Fatalf("file alone should wait for a question, got %v, %v", job, err)
	}
}

func TestCrewFileThenSeparateQuestionSurvivesRestart(t *testing.T) {
	const content = "#define FIXTURE_NUMBER 309175\n"
	var downloads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloads.Add(1)
		fmt.Fprint(w, content)
	}))
	defer server.Close()
	dbPath := filepath.Join(t.TempDir(), "crew.db")
	c := newTestCrew(t, dbPath)
	p := &Platform{crew: c, allowFrom: "alice,bob", client: server.Client()}
	payload := fmt.Sprintf(`{"event_id":"upload","body":{"event":"single_chat","user_account":"alice","data":{"msgid":"m1","msg_type":"file","file":{"name":"example.h","url":%q}}}}`, server.URL+"/download?secret=fixture")
	var f tuituiFrame
	if err := json.Unmarshal([]byte(payload), &f); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := p.persistFrame([]byte(payload), &f); err != nil {
			t.Fatal(err)
		}
	}
	var receipts int
	if err := c.db.QueryRow("SELECT count(*) FROM outbox WHERE body LIKE '%example.h%'").Scan(&receipts); err != nil || receipts != 1 {
		t.Fatal(receipts, err)
	}
	if downloads.Load() != 0 {
		t.Fatal("download before asked")
	}
	cfg := c.cfg
	c.db.Close()
	restarted, err := openCrew(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.db.Close()
	p.crew = restarted
	restarted.loadFile = p.fetchCrewFile
	deliver(t, restarted, "status", "alice", "/status")
	deliver(t, restarted, "question", "alice", "What is in this file?")
	job, err := restarted.claim()
	if err != nil || job == nil || job.File == nil || job.PendingFile != nil {
		t.Fatalf("attachment not bound: %v, %v", job, err)
	}
	var staged string
	session := &crewImageSession{events: make(chan core.Event, 1), onSend: func(prompt string, images []core.ImageAttachment) error {
		_, tail, ok := strings.Cut(prompt, "The current user attached a file at ")
		encoded, _, end := strings.Cut(tail, ". Read it as data")
		if !ok || !end || !strings.Contains(prompt, "What is in this file?") || strings.Contains(prompt, server.URL) || len(images) != 0 {
			return errors.New("did not preserve the caption and private file path")
		}
		var err error
		staged, err = strconv.Unquote(encoded)
		if err != nil {
			return err
		}
		if filepath.Base(staged) != "example.h" || !strings.HasPrefix(staged, filepath.Dir(dbPath)+string(os.PathSeparator)) || strings.HasPrefix(staged, cfg.Work+string(os.PathSeparator)) {
			return errors.New("untrusted filename or incorrect staging root")
		}
		data, err := os.ReadFile(staged)
		if err != nil {
			return err
		}
		if string(data) != content {
			return errors.New("incorrect file bytes")
		}
		return nil
	}}
	core.RegisterAgent("codex", func(map[string]any) (core.Agent, error) { return &crewImageAgent{session}, nil })
	answer, err := restarted.ask(context.Background(), job)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(staged); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged data was not removed: %v", err)
	}
	if err = restarted.complete(job, answer, nil); err != nil {
		t.Fatal(err)
	}
	deliver(t, restarted, "unrelated", "alice", "How are you?")
	after, err := restarted.claim()
	if err != nil || after == nil || after.File != nil || after.PendingFile != nil || downloads.Load() != 1 {
		t.Fatal("stale attachment carried to unrelated turn", err)
	}
}

func TestCrewFileDoesNotCrossUsersOrNewConversations(t *testing.T) {
	c := newTestCrew(t, filepath.Join(t.TempDir(), "crew.db"))
	file := tuituiFile{Name: "private.txt", URL: "https://media.example.invalid/old"}
	if err := c.accept(crewInput{ID: "file", Key: "file", User: "alice", File: &file}); err != nil {
		t.Fatal(err)
	}
	deliver(t, c, "new", "alice", "/new")
	deliver(t, c, "bob", "bob", "read my file")
	job, err := c.claim()
	if err != nil || job == nil || job.Owner != "bob" || job.File != nil {
		t.Fatal(job, err)
	}
}
