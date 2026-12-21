package dockerctl

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	"ange-chrome/internal/testpipe"
)

func TestManagedContainerNamingGuardAndPoolOperations(t *testing.T) {
	// 1. Strict regex whitelist ^ange-chrome-u-[a-z0-9-]+$
	validNames := []string{
		"ange-chrome-u-standalone",
		"ange-chrome-u-0123456789abcdef",
		"ange-chrome-u-a1-b2",
	}
	for _, name := range validNames {
		if err := ValidateManagedContainerName(name); err != nil {
			t.Fatalf("ValidateManagedContainerName(%q) unexpected error: %v", name, err)
		}
	}

	forbiddenNames := []string{
		"",
		"ange-chrome-gateway",
		"ange-chrome-socket-proxy",
		"ange-chrome-browser",
		"ange-chrome-u-",
		"ANGE-CHROME-U-0123456789abcdef",
		"ange-chrome-u-abc_def",
		"ange-chrome-u-../gateway",
		"postgres",
	}
	for _, name := range forbiddenNames {
		if err := ValidateManagedContainerName(name); !errors.Is(err, ErrUnmanagedContainerName) {
			t.Fatalf("ValidateManagedContainerName(%q) expected ErrUnmanagedContainerName, got %v", name, err)
		}
	}

	// 2. Verify CreateContainer, InspectContainer (labels + mounts), ListManagedContainers, and RemoveContainer
	var (
		httpHits    atomic.Int32
		mu          sync.Mutex
		createdName string
		createdBody map[string]any
		removedName string
		removedQry  string
	)

	srv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1.45/containers/create":
			raw, _ := io.ReadAll(r.Body)
			var payload map[string]any
			_ = json.Unmarshal(raw, &payload)
			mu.Lock()
			createdName = r.URL.Query().Get("name")
			createdBody = payload
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"cid_u_0123456789abcdef"}`))

		case r.Method == http.MethodGet && r.URL.Path == "/v1.45/containers/ange-chrome-gateway/json":
			_, _ = w.Write([]byte(`{
				"Id":"cid_gw",
				"Name":"/ange-chrome-gateway",
				"State":{"Status":"running","Running":true,"ExitCode":0},
				"Config":{"Labels":{"app":"gateway"}},
				"Mounts":[
					{"Type":"bind","Source":"/opt/ange-chrome/data/gateway","Destination":"/data","RW":true},
					{"Type":"bind","Source":"/opt/ange-chrome/init","Destination":"/init-scripts","RW":false}
				]
			}`))

		case r.Method == http.MethodGet && r.URL.Path == "/v1.45/containers/json":
			// Return one managed user container plus one unmanaged container to verify client-side guard filtering
			_, _ = w.Write([]byte(`[
				{
					"Id":"cid_u_0123456789abcdef",
					"Names":["/ange-chrome-u-0123456789abcdef"],
					"State":"running",
					"Status":"Up 2 minutes",
					"Labels":{
						"ange.chrome.managed":"true",
						"ange.chrome.workspace":"ange-panel/u1",
						"ange.chrome.namespace":"ange-panel",
						"ange.chrome.user":"u1",
						"ange.chrome.slug":"u-0123456789abcdef",
						"ange.chrome.ui_mode":"immersive"
					}
				},
				{
					"Id":"cid_rogue",
					"Names":["/ange-chrome-gateway"],
					"State":"running",
					"Status":"Up 5 minutes",
					"Labels":{"ange.chrome.managed":"true"}
				}
			]`))

		case r.Method == http.MethodDelete && r.URL.Path == "/v1.45/containers/ange-chrome-u-0123456789abcdef":
			mu.Lock()
			removedName = "ange-chrome-u-0123456789abcdef"
			removedQry = r.URL.RawQuery
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli, err := NewClientWithDialer("socket-proxy:2375", "v1.45", func(ctx context.Context, network, addr string) (net.Conn, error) {
		return srv.Listener.DialContext(ctx, network, addr)
	})
	if err != nil {
		t.Fatalf("NewClientWithDialer: %v", err)
	}

	ctx := context.Background()

	// Unmanaged container names MUST be blocked client-side with ZERO HTTP calls!
	if _, err := cli.CreateContainer(ctx, CreateContainerSpec{
		Name:  "ange-chrome-gateway",
		Image: "lscr.io/linuxserver/chrome:latest",
	}); !errors.Is(err, ErrUnmanagedContainerName) {
		t.Fatalf("expected ErrUnmanagedContainerName on CreateContainer, got %v", err)
	}
	if err := cli.RemoveContainer(ctx, "ange-chrome-socket-proxy", true); !errors.Is(err, ErrUnmanagedContainerName) {
		t.Fatalf("expected ErrUnmanagedContainerName on RemoveContainer, got %v", err)
	}
	if gotHits := httpHits.Load(); gotHits != 0 {
		t.Fatalf("expected 0 HTTP requests for rejected unmanaged container names, got %d", gotHits)
	}

	// Valid CreateContainer
	cid, err := cli.CreateContainer(ctx, CreateContainerSpec{
		Name:        "ange-chrome-u-0123456789abcdef",
		Image:       "lscr.io/linuxserver/chrome:latest",
		Env:         []string{"BROWSER_KIOSK=true"},
		Labels:      map[string]string{LabelWorkspaceKey: "ange-panel/u1", LabelUIMode: "immersive"},
		Binds:       []string{"/opt/ange-chrome/data/users/u-0123456789abcdef/config:/config"},
		NetworkMode: "ange-chrome-net",
		ShmSize:     1073741824,
	})
	if err != nil || cid != "cid_u_0123456789abcdef" {
		t.Fatalf("CreateContainer: cid=%q err=%v", cid, err)
	}
	mu.Lock()
	if createdName != "ange-chrome-u-0123456789abcdef" {
		t.Fatalf("createdName = %q", createdName)
	}
	lbls, _ := createdBody["Labels"].(map[string]any)
	if lbls[LabelManaged] != "true" || lbls[LabelUIMode] != "immersive" {
		t.Fatalf("unexpected Labels in create payload: %+v", lbls)
	}
	mu.Unlock()

	// InspectContainer parses Mounts & Labels
	gwState, err := cli.InspectContainer(ctx, "ange-chrome-gateway")
	if err != nil {
		t.Fatalf("InspectContainer gateway: %v", err)
	}
	if len(gwState.Mounts) != 2 || gwState.Mounts[0].Destination != "/data" || gwState.Labels["app"] != "gateway" {
		t.Fatalf("unexpected gateway inspect state: %+v", gwState)
	}

	// ListManagedContainers filters strictly to ^ange-chrome-u-[a-z0-9-]+$
	managed, err := cli.ListManagedContainers(ctx)
	if err != nil {
		t.Fatalf("ListManagedContainers: %v", err)
	}
	if len(managed) != 1 || managed[0].Name != "ange-chrome-u-0123456789abcdef" || managed[0].Labels[LabelUIMode] != "immersive" {
		t.Fatalf("unexpected managed list: %+v", managed)
	}

	// Valid RemoveContainer
	if err := cli.RemoveContainer(ctx, "ange-chrome-u-0123456789abcdef", true); err != nil {
		t.Fatalf("RemoveContainer: %v", err)
	}
	mu.Lock()
	if removedName != "ange-chrome-u-0123456789abcdef" || removedQry != "force=1" {
		t.Fatalf("unexpected remove call: name=%q query=%q", removedName, removedQry)
	}
	mu.Unlock()
}
