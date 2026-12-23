// Run from the repository root with a local checkout of new-api-plugins:
// PLUGIN_REPOSITORY=$(cd ../new-api-plugins && pwd) go test -count=1 ./.github/release
package release

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/plugins"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Reviewed against QuantumNous/new-api-plugins at 18cb3a37. Both sides
// are pinned by path. Re-audit the diff before changing either digest.
type digests struct {
	host, marketplace string
}

var reviewed = map[string]digests{
	// Kasi removes numberOfVideos and forces sampleCount=1 for Veo.
	"plugins/tasks/google/1.2.0/plugin.js": {
		host:        "f746a2d1b5935bd2df2492f75b6c38c0e874698904d03ee2043cbe70d9d670f3",
		marketplace: "deb68290adbda09cf98314260df661439e35d8bd912ec42cd475dab714d00179",
	},
	// Vertex Omni retains duration-based prices and validates completion
	// counts before replacing the reserved quota.
	"plugins/tasks/vertex-ai/1.3.1/plugin.js": {
		host:        "0e244c606f32c244acba87c706fe29fda15678d8d1117eb40bedbb4523f7add2",
		marketplace: "6efae5949e8f5ab8225c9a900c24d8daae34688c45505290a1d3dae3d7bb9257",
	},
	// Scope documentation only: regex rules and explicit confirmation.
	"docs/plugin-api/v1.md": {
		host:        "4f87d7583d0c8e692088ba791d081f6d0529bce1d7afd9d494990936377507b1",
		marketplace: "78dc783173b86ad6594ab049d56c6414bef1e9e02de787f45cf40d231fd1e72a",
	},
	"docs/plugin-api/v1.d.ts": {
		host:        "4842cf0259315ee5c2073e3d1d1e6450f9408ff46d343d117bddf40a583aa0af",
		marketplace: "be241caee7ca365724d78e4eb4924eb0669c32747561545362a18cef90a3ca45",
	},
	"docs/plugin-api/v1.schema.json": {
		host:        "4977fff0df6dfd890d51b1dc6f6e9728bef9f24dca58cdd7d1696cffe18f0a84",
		marketplace: "56c11235ee261d48f68639b3d0d2951c697e2820144d155d9d56b613bb31e80d",
	},
}

func compatible(name string, got digests) bool {
	pair, known := reviewed[name]
	if !known {
		return got.host == got.marketplace
	}
	// Do not accept rolling the host back to the marketplace copy.
	return got == pair || (got.host == pair.host && got.marketplace == pair.host)
}

func checkCompatibility(t *testing.T, name string, host, published []byte) {
	t.Helper()
	got := digests{host: fmt.Sprintf("%x", sha256.Sum256(host)), marketplace: fmt.Sprintf("%x", sha256.Sum256(published))}
	require.True(t, compatible(name, got), "%s: unreviewed change (host %s, marketplace %s)", name, got.host, got.marketplace)
	if got.host != got.marketplace {
		t.Logf("%s: reviewed Kasi difference (host %s, marketplace %s)", name, got.host, got.marketplace)
	}
}

func TestReviewedDifferences(t *testing.T) {
	for name, pair := range reviewed {
		t.Run(name, func(t *testing.T) {
			assert.True(t, compatible(name, pair))
			assert.False(t, compatible("other/"+name, pair))
			assert.False(t, compatible(name, digests{pair.marketplace, pair.host}))
			assert.False(t, compatible(name, digests{pair.marketplace, pair.marketplace}))
			assert.False(t, compatible(name, digests{pair.host, "changed"}))
			assert.False(t, compatible(name, digests{"changed", pair.marketplace}))
			assert.True(t, compatible(name, digests{pair.host, pair.host}))
		})
	}
}

type indexedFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

type version struct {
	indexedFile
	Version   string      `json:"version"`
	Changelog indexedFile `json:"changelog"`
}

type entry struct {
	Key      string      `json:"key"`
	Latest   string      `json:"latest"`
	Versions []version   `json:"versions"`
	Icon     indexedFile `json:"iconFile"`
}

func checkIndexedFile(t *testing.T, repo *os.Root, file indexedFile, wantPath string) []byte {
	t.Helper()
	require.Equal(t, wantPath, file.Path, "index.json path")
	data, err := repo.ReadFile(wantPath)
	require.NoError(t, err)
	require.NotEmpty(t, data, "%s is empty", wantPath)
	assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256(data)), file.SHA256, "%s has a stale index.json digest", wantPath)
	return data
}

func TestPluginSync(t *testing.T) {
	dir := os.Getenv("PLUGIN_REPOSITORY")
	require.NotEmpty(t, dir, "set PLUGIN_REPOSITORY to the new-api-plugins checkout")
	repo, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer repo.Close()

	data, err := repo.ReadFile("index.json")
	require.NoError(t, err)
	var index struct {
		IndexVersion int     `json:"indexVersion"`
		Plugins      []entry `json:"plugins"`
	}
	require.NoError(t, common.Unmarshal(data, &index))
	require.Equal(t, 1, index.IndexVersion)
	byKey := make(map[string]entry, len(index.Plugins))
	for _, p := range index.Plugins {
		_, exists := byKey[p.Key]
		require.False(t, exists, "duplicate index key %q", p.Key)
		byKey[p.Key] = p
	}

	// The host compiled and registered the embedded modules at startup. Treat
	// the marketplace as data only. It also contains plugins we don't bundle.
	builtins := jsplugin.DefaultRegistry.Generation().Plugins()
	require.NotEmpty(t, builtins)
	for _, plugin := range builtins {
		key, want := plugin.Meta.Key, plugin.Meta.Version
		t.Run(key+"@"+want, func(t *testing.T) {
			p, ok := byKey[key]
			require.True(t, ok, "missing plugin %s in index.json", key)
			require.Equal(t, want, p.Latest, "marketplace latest must match the built-in version")
			var matches []version
			for _, v := range p.Versions {
				if v.Version == want {
					matches = append(matches, v)
				}
			}
			require.Len(t, matches, 1, "expected exactly one index entry for %s@%s", key, want)
			v := matches[0]
			base := path.Join("plugins/tasks", key)
			published := checkIndexedFile(t, repo, v.indexedFile, path.Join(base, want, "plugin.js"))
			source, err := plugins.Source(key)
			require.NoError(t, err)
			checkCompatibility(t, v.Path, []byte(source), published)
			checkIndexedFile(t, repo, v.Changelog, path.Join(base, want, "CHANGELOG.md"))

			if mediaType, icon, ok := plugins.Icon(key); ok {
				name := "icon.svg"
				if mediaType == "image/png" {
					name = "icon.png"
				}
				logo := checkIndexedFile(t, repo, p.Icon, path.Join(base, name))
				assert.Equal(t, sha256.Sum256(icon), sha256.Sum256(logo), "%s differs from the built-in icon", p.Icon.Path)
			}
		})
	}

	for _, name := range []string{"v1.md", "v1.d.ts", "v1.schema.json"} {
		t.Run(name, func(t *testing.T) {
			source, err := os.ReadFile(filepath.Join("..", "..", "pluginkit", name))
			require.NoError(t, err)
			published, err := repo.ReadFile(path.Join("docs/plugin-api", name))
			require.NoError(t, err)
			checkCompatibility(t, path.Join("docs/plugin-api", name), source, published)
		})
	}
}
