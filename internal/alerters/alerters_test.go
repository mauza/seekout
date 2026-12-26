package alerters

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mauza/seekout/internal/netguard"
	"github.com/pocketbase/pocketbase/core"
)

func TestAlertersRefuseInternalTargets(t *testing.T) {
	allowPrivate := netguard.AllowPrivate
	netguard.AllowPrivate = false
	t.Cleanup(func() { netguard.AllowPrivate = allowPrivate })
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()

	for _, info := range Infos() {
		t.Run(info.Type, func(t *testing.T) {
			config := map[string]any{}
			for _, field := range info.Fields {
				switch {
				case field.Type == "url":
					config[field.Key] = target.URL
				case field.Required:
					config[field.Key] = "test"
				}
			}
			collection := core.NewBaseCollection("alerters")
			collection.Fields.Add(&core.TextField{Name: "type"}, &core.JSONField{Name: "config"})
			rec := core.NewRecord(collection)
			rec.Set("type", info.Type)
			rec.Set("config", config)
			alerter, err := For(rec)
			if err != nil {
				t.Fatal(err)
			}
			if err := alerter.Send(context.Background(), rec, Alert{Title: "test"}); !errors.Is(err, netguard.ErrInternal) {
				t.Fatalf("send returned %v; alerters must use netguard.Client to keep user-supplied targets from reaching internal addresses", err)
			}
		})
	}
}
