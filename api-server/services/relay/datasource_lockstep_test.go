package relay

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// Every field api-server sends in a proxy datasource must exist in
// relay-server's DatasourceConfig: the relay decodes api-server's push and
// pre-save test into that struct and re-marshals it to the forager, so a field
// it lacks is dropped without an error. That is how the sealed credentials
// first went missing (#44486).
func TestProxyDatasourceConfigMatchesRelayServerModel(t *testing.T) {
	path := filepath.Join("..", "..", "..", "collector-server", "k8s-collector", "relay-server", "pkg", "models", "models.go")
	src, err := os.ReadFile(path)
	if err != nil {
		t.Skipf("relay-server source not present (%v)", err)
	}
	body := regexp.MustCompile(`(?s)type DatasourceConfig struct \{(.*?)\n\}`).FindSubmatch(src)
	if body == nil {
		t.Fatal("relay-server DatasourceConfig not found")
	}
	relayTags := map[string]bool{}
	for _, m := range regexp.MustCompile(`json:"([a-z_]+)`).FindAllSubmatch(body[1], -1) {
		relayTags[string(m[1])] = true
	}
	typ := reflect.TypeOf(ProxyDatasourceConfig{})
	for i := 0; i < typ.NumField(); i++ {
		tag := strings.Split(typ.Field(i).Tag.Get("json"), ",")[0]
		if tag != "" && tag != "-" && !relayTags[tag] {
			t.Errorf("api-server sends %q but relay-server's DatasourceConfig drops it", tag)
		}
	}
}
