package tuitui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"

	"github.com/chenhg5/cc-connect/core"
	"path/filepath"
	"testing"
)

func TestCrewImageWithoutCaptionIsAccepted(t *testing.T) {
	c := newTestCrew(t, filepath.Join(t.TempDir(), "crew.db"))
	p := &Platform{crew: c, allowFrom: "alice"}
	raw := []byte(`{"event_id":"image","body":{"event":"single_chat","user_account":"alice","data":{"msgid":"m1","msg_type":"image","images":["https://media.example.invalid/a.png"]}}}`)
	var f tuituiFrame
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if err := p.persistFrame(raw, &f); err != nil {
		t.Fatal(err)
	}
	job, err := c.active()
	if err != nil || job == nil || job.State != "queued" {
		t.Fatalf("image message silently ignored: %v, %v", job, err)
	}
}

func TestCrewMixedImageReachesAgentBeforeSignedURLIsDiscarded(t *testing.T) {
	var fetches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		if err := png.Encode(w, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	c := newTestCrew(t, filepath.Join(t.TempDir(), "crew.db"))
	p := &Platform{crew: c, client: server.Client(), allowFrom: "alice"}
	c.loadImages = p.fetchCrewImages
	raw := []byte(fmt.Sprintf(`{"event_id":"mixed-1","body":{"event":"single_chat","user_account":"alice","data":{"msgid":"m1","msg_type":"mixed","text":"read this image","images":[%q]}}}`, server.URL))
	var frame tuituiFrame
	if err := json.Unmarshal(raw, &frame); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := p.persistFrame(raw, &frame); err != nil {
			t.Fatal(err)
		}
	}
	if fetches.Load() != 0 {
		t.Fatal("download blocked event commit")
	}
	job, err := c.claim()
	if err != nil || job == nil {
		t.Fatal(job, err)
	}
	var transient string
	session := &crewImageSession{
		events: make(chan core.Event, 1),
		onSend: func(prompt string, images []core.ImageAttachment) error {
			if !strings.Contains(prompt, "read this image") || strings.Contains(prompt, server.URL) {
				return errors.New("original caption was lost or signed URL leaked to the model")
			}
			if len(images) != 1 || images[0].MimeType != "image/png" || len(images[0].Data) == 0 {
				return errors.New("the model did not receive the image bytes")
			}
			transient = images[0].TransientDir
			if transient == "" || transient == c.cfg.Work || strings.HasPrefix(transient, c.cfg.Work+string(os.PathSeparator)) {
				return errors.New("attachment staged in business checkout")
			}
			return nil
		},
	}
	core.RegisterAgent("codex", func(map[string]any) (core.Agent, error) { return &crewImageAgent{session}, nil })
	answer, err := c.ask(context.Background(), job)
	if err != nil {
		t.Fatal(err)
	}
	if fetches.Load() != 1 {
		t.Fatalf("received %d downloads, want 1", fetches.Load())
	}
	if _, err = os.Stat(transient); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging file not cleaned up: %v", err)
	}
	if err = c.complete(job, answer, nil); err != nil {
		t.Fatal(err)
	}
	task := currentJob(t, c)
	if len(task.ImageURLs) != 0 || task.State != "idle" {
		t.Fatal("completed image turn kept an expired signed URL")
	}
}

type crewImageAgent struct{ session *crewImageSession }

func (a *crewImageAgent) Name() string { return "codex" }
func (a *crewImageAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	return a.session, nil
}
func (a *crewImageAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (a *crewImageAgent) Stop() error { return nil }

type crewImageSession struct {
	events chan core.Event
	onSend func(string, []core.ImageAttachment) error
}

func (s *crewImageSession) Send(prompt, _ string, images []core.ImageAttachment, _ []core.FileAttachment) error {
	if err := s.onSend(prompt, images); err != nil {
		return err
	}
	s.events <- core.Event{Type: core.EventResult, Content: "read successfully"}
	return nil
}
func (*crewImageSession) RespondPermission(string, core.PermissionResult) error { return nil }
func (s *crewImageSession) Events() <-chan core.Event                           { return s.events }
func (*crewImageSession) CurrentSessionID() string                              { return "fixture" }
func (*crewImageSession) Alive() bool                                           { return true }
func (*crewImageSession) Close() error                                          { return nil }

func TestCrewImageFailureReturnsToChatWithoutModel(t *testing.T) {
	c := newTestCrew(t, filepath.Join(t.TempDir(), "crew.db"))
	c.loadImages = func(context.Context, []string) ([]core.ImageAttachment, error) { return nil, errCrewImage }
	in := crewInput{ID: "image", Key: "image", User: "alice", Text: "read", Images: []string{"https://media.example.invalid/a.png"}}
	if err := c.accept(in); err != nil {
		t.Fatal(err)
	}
	job, err := c.claim()
	if err != nil || job == nil {
		t.Fatal(job, err)
	}
	answer, fail := c.ask(context.Background(), job)
	if !errors.Is(fail, errCrewImage) {
		t.Fatal(fail)
	}
	if err = c.complete(job, answer, fail); err != nil {
		t.Fatal(err)
	}
	task := currentJob(t, c)
	if task.State != "idle" || !strings.Contains(task.Progress, "没能读取") || len(task.ImageURLs) != 0 {
		t.Fatalf("image failure not surfaced: %+v", task)
	}
}
