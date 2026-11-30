package inventory

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

func eventually(t *testing.T, ctx context.Context, observe func() bool) {
	t.Helper()
	for !observe() {
		select {
		case <-ctx.Done():
			t.Fatal("timed out waiting for expected inventory")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func TestWatchRecovery(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for _, handshake := range []bool{false, true} {
		t.Run(fmt.Sprintf("http410_%t", handshake), func(t *testing.T) { testTransportRecovery(t, handshake) })
	}
}

func testTransportRecovery(t *testing.T, handshake bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ns := corev1.SchemeGroupVersion.WithKind("Namespace")
	object := func(name, version string) map[string]any {
		o := fixtureObject(ns, name)
		o.SetResourceVersion(version)
		data, err := json.Marshal(o)
		if err != nil {
			t.Fatal(err)
		}
		var result map[string]any
		if err := json.Unmarshal(data, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	var mu sync.Mutex
	lists := 0
	watches := 0
	relistStarted := make(chan struct{})
	resumeRelist := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/namespaces" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		mu.Lock()
		if q.Get("watch") == "" {
			lists++
			count := lists
			mu.Unlock()
			rv := "10"
			items := []map[string]any{object("old", "2")}
			token := ""
			switch count {
			case 1:
				token = "next"
			case 2:
				if q.Get("continue") != "next" {
					t.Error("missing pagination token")
				}
				items = nil
			default:
				rv = "20"
				if count == 3 {
					close(relistStarted)
					select {
					case <-resumeRelist:
					case <-r.Context().Done():
						return
					}
				}
			}
			if items == nil {
				items = []map[string]any{}
			}
			for _, item := range items {
				delete(item, "kind")
				delete(item, "apiVersion")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "NamespaceList", "apiVersion": "v1", "metadata": map[string]string{"resourceVersion": rv, "continue": token}, "items": items})
			return
		}
		watches++
		count := watches
		mu.Unlock()
		send := func(event string, obj any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"type": event, "object": obj})
			w.(http.Flusher).Flush()
		}
		switch count {
		case 1:
			if q.Get("resourceVersion") != "10" {
				t.Error("watch did not start at list RV")
			}
			send("ADDED", object("short-lived", "11"))
			send("DELETED", object("short-lived", "12"))
			send("ADDED", object("owned", "13"))
			send("BOOKMARK", map[string]any{"kind": "Namespace", "apiVersion": "v1", "metadata": map[string]string{"resourceVersion": "14"}})
		case 2:
			if q.Get("resourceVersion") != "14" {
				t.Error("watch did not resume at bookmark")
			}
			expired := map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": "Expired", "code": 410}
			if handshake {
				w.WriteHeader(http.StatusGone)
				_ = json.NewEncoder(w).Encode(expired)
				return
			}
			send("ERROR", expired)
		default:
			if q.Get("resourceVersion") != "20" {
				t.Error("watch did not resume after relist")
			}
			<-r.Context().Done()
		}
	}))
	defer server.Close()
	config := filepath.Join(t.TempDir(), "config")
	data := fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: test\n  cluster: {server: %s}\ncontexts:\n- name: test\n  context: {cluster: test, user: test}\ncurrent-context: test\nusers:\n- name: test\n  user: {}\n", server.URL)
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if handshake {
		t.Setenv("KUBECONFIG", config)
		config = ""
	}
	o, err := Start(ctx, config, "attempt-1", []Collection{{Kind: ns, Resource: "namespaces"}})
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	select {
	case <-relistStarted:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	during, err := o.BeginExecution("during-relist")
	if err != nil {
		t.Fatal(err)
	}
	close(resumeRelist)
	eventually(t, ctx, func() bool {
		s := o.Snapshot()
		mu.Lock()
		resumed := watches >= 3
		mu.Unlock()
		return resumed && len(s.History) == 2 && s.History[0].UID == types.UID("Namespace-owned") && s.History[1].UID == types.UID("Namespace-short-lived") && len(s.Survivors) == 0 && len(s.Gaps) == 1
	})
	if gaps := during.Snapshot().Gaps; len(gaps) != 1 {
		t.Fatalf("execution that started during the relist has gaps %v", gaps)
	}
	after, err := o.BeginExecution("after-relist")
	if err != nil {
		t.Fatal(err)
	}
	if s := after.Snapshot(); len(s.Gaps) != 0 || len(s.History) != 0 {
		t.Fatalf("execution after recovery started with %+v", s)
	}
}
