package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	vaulticv1 "github.com/vaultic/k8s-operator/api/v1"
)

// folderServer answers like Vaultic's export for a root HOST, /db/HOST and /db/PORT, and records
// the query of every request.
func folderServer(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	var queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		q := r.URL.Query()
		switch {
		case q.Get("recursive") == "true" && q.Get("flatten") == "prefix":
			_ = json.NewEncoder(w).Encode(map[string]string{"HOST": "root", "DB__HOST": "db", "DB__PORT": "5432"})
		case q.Get("recursive") == "true":
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "The same key exists in more than one folder: HOST (/db/HOST, HOST)"})
		case q.Get("path") == "/db":
			_ = json.NewEncoder(w).Encode(map[string]string{"HOST": "db", "PORT": "5432"})
		case q.Get("path") == "" || q.Get("path") == "/":
			_ = json.NewEncoder(w).Encode(map[string]string{"HOST": "root"})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "Folder not found"})
		}
	}))
	t.Cleanup(server.Close)
	return server, &queries
}

func TestVaulticSecretReconciler_Folders(t *testing.T) {
	tests := []struct {
		name    string
		spec    func(*vaulticv1.VaulticSecretSpec)
		want    map[string]string
		queries []string
	}{
		{"root by default, same request as before folders", func(*vaulticv1.VaulticSecretSpec) {},
			map[string]string{"HOST": "root"}, []string{""}},
		{"one folder", func(s *vaulticv1.VaulticSecretSpec) { s.Path = "/db" },
			map[string]string{"HOST": "db", "PORT": "5432"}, []string{"path=%2Fdb"}},
		{"recursive with prefixed names", func(s *vaulticv1.VaulticSecretSpec) { s.Recursive = true; s.Flatten = "prefix" },
			map[string]string{"HOST": "root", "DB__HOST": "db", "DB__PORT": "5432"}, []string{"flatten=prefix&recursive=true"}},
		{"keys by absolute path only fetch their folder", func(s *vaulticv1.VaulticSecretSpec) {
			s.Keys = []vaulticv1.KeyMapping{{From: "/db/HOST", To: "db-host"}, {From: "/db/PORT"}}
		}, map[string]string{"db-host": "db", "PORT": "5432"}, []string{"path=%2Fdb"}},
		{"bare keys come from path, absolute ones from anywhere", func(s *vaulticv1.VaulticSecretSpec) {
			s.Path = "/db"
			s.Keys = []vaulticv1.KeyMapping{{From: "PORT"}, {From: "/HOST"}}
		}, map[string]string{"PORT": "5432", "HOST": "root"}, []string{"path=%2F", "path=%2Fdb"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server, queries := folderServer(t)
			f := runSecretTypeReconcile(t, nil, func(s *vaulticv1.VaulticSecretSpec) { s.ServerURL = server.URL; tc.spec(s) })
			if f.err != nil {
				t.Fatalf("unexpected error: %v", f.err)
			}
			got := map[string]string{}
			for k, v := range f.target("app").Data {
				got[k] = string(v)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("expected data %v, got %v", tc.want, got)
			}
			if !reflect.DeepEqual(*queries, tc.queries) {
				t.Errorf("expected queries %q, got %q", tc.queries, *queries)
			}
		})
	}
}

// A collision or a folder that doesn't exist must fail the sync, not write a partial Secret.
func TestVaulticSecretReconciler_FolderErrors(t *testing.T) {
	for name, spec := range map[string]func(*vaulticv1.VaulticSecretSpec){
		"collision":      func(s *vaulticv1.VaulticSecretSpec) { s.Recursive = true },
		"missing folder": func(s *vaulticv1.VaulticSecretSpec) { s.Path = "/typo" },
	} {
		t.Run(name, func(t *testing.T) {
			server, _ := folderServer(t)
			f := runSecretTypeReconcile(t, nil, func(s *vaulticv1.VaulticSecretSpec) { s.ServerURL = server.URL; spec(s) })
			if f.err == nil {
				t.Fatal("expected an error so the workqueue backs off")
			}
			if cond, _ := f.ready(); cond.Reason != "FetchFailed" {
				t.Errorf("expected reason FetchFailed, got %q", cond.Reason)
			}
		})
	}
}
