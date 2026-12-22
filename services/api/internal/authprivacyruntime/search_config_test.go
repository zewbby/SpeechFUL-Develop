package authprivacyruntime

import (
	"encoding/json"
	"testing"
)

func TestSearchConfigurationDefaultsOffAndValidates(t *testing.T) {
	var empty Config
	if err := json.Unmarshal([]byte(`{}`), &empty); err != nil || empty.Search != nil {
		t.Fatal("search must remain absent/default-off")
	}
	var off Config
	if err := json.Unmarshal([]byte(`{"search":{"enabled":false,"embeddingModel":"mock-model","embeddingDimension":8}}`), &off); err != nil {
		t.Fatal(err)
	}
	if off.Search == nil || off.Search.Enabled || off.Search.Validate() != nil {
		t.Fatal("default-off search config rejected")
	}
	var bad Config
	if err := json.Unmarshal([]byte(`{"search":{"embeddingClient":"http"}}`), &bad); err != nil {
		t.Fatal(err)
	}
	if err := bad.Search.Validate(); err == nil {
		t.Fatal("http embedding client without endpoint accepted")
	}
}
