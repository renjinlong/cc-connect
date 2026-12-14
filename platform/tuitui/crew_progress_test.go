package tuitui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCrewFollowupSendsFreshProgressCardThenEditsIt(t *testing.T) {
	c := newTestCrew(t, filepath.Join(t.TempDir(), "crew.db"))
	var requests []string
	sendCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			ToUsers     json.RawMessage                       `json:"tousers"`
			Interactive struct{ Body struct{ Title string } } `json:"interactive"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		requests = append(requests, r.URL.Path+" "+string(payload.ToUsers)+" "+payload.Interactive.Body.Title)
		if r.URL.Path == "/robot/message/custom/send" {
			sendCount++
			fmt.Fprintf(w, `{"errcode":0,"msgid":"card-%d"}`, sendCount)
		} else {
			fmt.Fprint(w, `{"errcode":0}`)
		}
	}))
	defer server.Close()
	p := &Platform{crew: c, apiBase: server.URL, client: server.Client(), outboundEcho: map[string]time.Time{}}
	send := func() {
		t.Helper()
		if err := p.flush(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	deliver(t, c, "1", "alice", "list files")
	send()
	id := currentJob(t, c).ID
	respond(t, c, "There are files.")
	send()
	send()
	deliver(t, c, "2", "alice", "what is in this directory?")
	run, err := c.claim()
	if err != nil || run == nil || run.ID != id {
		t.Fatalf("follow-up did not resume the conversation: %v", err)
	}
	send()
	c.update(run, "test-model", "read")
	send()
	got := requests[len(requests)-2:]
	if !strings.Contains(got[0], "/send") || !strings.Contains(got[0], "进行中") || !strings.Contains(got[1], "/modify") || !strings.Contains(got[1], "card-3") || !strings.Contains(got[1], "进行中") {
		t.Fatalf("the follow-up should send one fresh progress card and update it: %v", got)
	}
}

func TestCrewChineseWorkspaceSwitchWithQuestion(t *testing.T) {
	dir := workspaceRepository(t)
	c, err := openCrew(crewConfig{Employee: "example", DB: filepath.Join(t.TempDir(), "crew.db"), Projects: map[string]crewProject{
		"editor": {Work: dir, Branch: "main", Prepared: true, Aliases: []string{"示例工程"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.db.Close()
	deliver(t, c, "1", "alice", "帮我切换到 示例工程 工作区 这个工作区下都有什么")
	job := currentJob(t, c)
	if job.Target == nil || job.Target.Name != "editor" || job.Stage != "chat" || job.State != "queued" || job.canWrite() || len(job.History) != 1 || job.History[0].Text != "这个工作区下都有什么" {
		t.Fatalf("workspace query was not queued against the intended checkout: %+v", job)
	}
	deliver(t, c, "2", "alice", "帮我切换到 未登记工程 工作区")
	if currentJob(t, c).Target.Name != "editor" {
		t.Fatal("an unregistered name changed the target")
	}
}
