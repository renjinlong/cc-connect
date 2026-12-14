package tuitui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestCrewCardAndReplay(t *testing.T) {
	c := newTestCrew(t, filepath.Join(t.TempDir(), "crew.db"))
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		var data map[string]any
		if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
			t.Error(err)
		}
		if data["msgtype"] == "interactive" && !strings.Contains(fmt.Sprint(data["interactive"]), "codex") {
			t.Error("card lacks engine")
		}
		if r.URL.Path == "/robot/message/custom/modify" && !strings.Contains(fmt.Sprint(data["tousers"]), "card-1") {
			t.Error("wrong message updated")
		}
		fmt.Fprint(w, `{"errcode":0,"msgids":[{"msgid":"card-1"}]}`)
	}))
	defer server.Close()
	p := &Platform{crew: c, apiBase: server.URL, client: server.Client(), allowFrom: "alice,bob", outboundEcho: map[string]time.Time{}}
	frame := func(raw string) {
		var f tuituiFrame
		if err := json.Unmarshal([]byte(raw), &f); err != nil {
			t.Fatal(err)
		}
		if err := p.persistFrame([]byte(raw), &f); err != nil {
			t.Fatal(err)
		}
	}
	frame(`{"event_id":"A","body":{"event":"single_chat","user_account":"alice","data":{"msgid":"msg-1","text":"/task example"}}}`)
	frame(`{"event_id":"B","body":{"event":"single_chat","user_account":"alice","data":{"msgid":"msg-1","text":"/task example"}}}`)
	if err := p.flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	respond(t, c, "SPEC\nexample requirement")
	for range 2 {
		if err := p.flush(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(paths) != 3 || !strings.HasSuffix(paths[2], "/modify") {
		t.Fatalf("not updated in place: %v", paths)
	}
	task := currentJob(t, c)
	click := func(event, actor, card string) {
		frame(fmt.Sprintf(`{"event_id":"%s","body":{"event":"interactive_action","data":{"message":{"user":{"account":"%s"},"msgid":"%s","action":[{"value":{"command":"approve","token":"%s"}}]}}}}`, event, actor, card, task.Pending))
	}
	click("C", "bob", "card-1")
	click("D", "alice", "card-0")
	if currentJob(t, c).State != "review" {
		t.Fatal("accepted wrong actor or wrong card")
	}
	click("E", "alice", "card-1")
	click("F", "alice", "card-1")
	if currentJob(t, c).Stage != "plan" {
		t.Fatal("button did not transition exactly once")
	}
	var count int
	if err := c.db.QueryRow("SELECT count(*) FROM approvals").Scan(&count); err != nil || count != 1 {
		t.Fatal("duplicate approval")
	}
}

func TestCrewACKOnlyAfterCommit(t *testing.T) {
	c := newTestCrew(t, filepath.Join(t.TempDir(), "tasks.db"))
	p := &Platform{crew: c, allowFrom: "alice"}
	up := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.Close()
		p.handleFrame(r.Context(), ws, []byte(`{"event_id":"one","body":{"event":"single_chat","user_account":"alice","data":{"msgid":"m","text":"test"}}}`))
	}))
	defer server.Close()
	for i := 0; i < 2; i++ {
		ws, _, err := websocket.DefaultDialer.Dial("ws"+server.URL[4:], nil)
		if err != nil {
			t.Fatal(err)
		}
		_, raw, err := ws.ReadMessage()
		ws.Close()
		if i == 0 {
			if err != nil || !strings.Contains(string(raw), "one") || currentJob(t, c).State != "queued" {
				t.Fatal("missing persisted input or ACK")
			}
			c.db.Close()
		} else if err == nil {
			t.Fatal("ACK issued despite storage failure")
		}
	}
}

func TestCrewRaceAndScope(t *testing.T) {
	c := newTestCrew(t, filepath.Join(t.TempDir(), "crew.db"))
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := c.accept(crewInput{ID: "one", Key: "one", User: "alice", Text: "/task x"}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	first := currentJob(t, c)
	if len(first.History) != 1 {
		t.Fatal("duplicate event")
	}
	respond(t, c, "SPEC\nA")
	deliver(t, c, "two", "alice", "/new")
	deliver(t, c, "three", "alice", "/clear_cur")
	deliver(t, c, "four", "alice", "/resume "+first.ID)
	if currentJob(t, c).ID != first.ID {
		t.Fatal("cleared another conversation")
	}
	deliver(t, c, "five", "alice", "/clear")
	if task, err := c.active(); err != nil || task != nil {
		t.Fatal("clear retained the active task")
	}
}

func TestCrewPatrolLifecycle(t *testing.T) {
	for _, mode := range []string{"pass", "failure", "wrong-device", "cancel", "renew"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			c := newTestCrew(t, filepath.Join(dir, "tasks.db"))
			work := workspaceRepository(t)
			c.cfg.Work = work
			cfg := filepath.Join(dir, "pool.json")
			c.cfg.Pool = cfg
			c.cfg.AgentFile = filepath.Join(dir, "agent.json")
			var mu sync.Mutex
			var released, renewed, polled bool
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch r.Method + " " + r.URL.Path {
				case "POST /v1/lease-requests":
					if r.Header.Get("Idempotency-Key") == "" {
						t.Error("missing idempotency")
					}
					fmt.Fprint(w, `{"request":{"state":"queued","id":"q"}}`)
				case "GET /v1/lease-requests/q":
					polled = true
					fmt.Fprintf(w, `{"request":{"state":"granted","id":"q","lease":{"id":"worker.l","deviceId":"slot","address":"test-device","platform":"android","expiresAt":"%s"}}}`, time.Now().Add(27*time.Second).UTC().Format(time.RFC3339))
				case "POST /v1/leases/worker.l/renew":
					renewed = true
					fmt.Fprintf(w, `{"expiresAt":"%s"}`, time.Now().Add(time.Minute).UTC().Format(time.RFC3339))
				case "DELETE /v1/leases/worker.l":
					released = true
					fmt.Fprint(w, `{"released":true}`)
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
					http.Error(w, "unexpected", 400)
				}
			}))
			defer gateway.Close()
			write := func(path, s string, perm os.FileMode) {
				if err := os.WriteFile(path, []byte(s), perm); err != nil {
					t.Fatal(err)
				}
			}
			write(c.cfg.AgentFile, `{"secret":"fixture"}`, 0600)
			write(cfg, fmt.Sprintf(`{"gateway":"%s","devices":[{"id":"slot","address":"test-device","serial":"match"}]}`, gateway.URL), 0600)
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			serial := "match"
			if mode == "wrong-device" {
				serial = "different"
			}
			write(filepath.Join(dir, "adb"), "#!/bin/sh\necho "+serial+"\n", 0700)
			code := "exit 0"
			if mode == "failure" {
				code = "exit 9"
			}
			if mode == "cancel" {
				code = "sleep 60"
			}
			if mode == "renew" {
				code = "sleep 11"
			}
			write(filepath.Join(dir, "patrol"), "#!/bin/sh\n[ \"$3\" = test-device ] || exit 12\n"+code+"\n", 0700)
			if err := os.Mkdir(filepath.Join(work, "patrol_test"), 0700); err != nil {
				t.Fatal(err)
			}
			write(filepath.Join(work, "patrol_test", "a_test.dart"), "", 0600)
			task := &crewTask{Run: "test-run", Stage: "work", Spec: "x", Plan: "y", Tests: []string{"patrol_test/a_test.dart"}}
			task.SpecHash = digest(task.Spec)
			task.PlanHash = digest(task.SpecHash + "\n" + task.Plan)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if mode == "cancel" {
				time.AfterFunc(500*time.Millisecond, cancel)
			}
			answer, err := c.patrol(ctx, task)
			mu.Lock()
			defer mu.Unlock()
			if !released || !polled {
				t.Fatalf("did not queue and release: polled=%v released=%v err=%v", polled, released, err)
			}
			if mode == "wrong-device" || mode == "cancel" {
				if err == nil {
					t.Fatal("unsafe success")
				}
			} else if err != nil || !strings.Contains(answer.Text, map[bool]string{true: "exit=9", false: "exit=0"}[mode == "failure"]) {
				t.Fatalf("%v %s", err, answer.Text)
			}
			if mode == "renew" && !renewed {
				t.Error("lease not renewed")
			}
		})
	}
}
