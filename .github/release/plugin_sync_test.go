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
	// Multipart JSON parsing keeps fixed client errors without binding the
	// parse exception. Alibaba also renames the image lookup callback index.
	"plugins/tasks/alibaba/1.6.0/plugin.js": {
		host:        "6eef218407465d2c33bc43b7898a6933b5f4151cadbc57850307bf1d6ae1a47f",
		marketplace: "f6b34b4f523c5f8f763d6ceb63e4f9388bfa92332bafcaae69f904e0d7ace339",
	},
	"plugins/tasks/doubao/1.5.1/plugin.js": {
		host:        "016106f32054be21e8cdee392017d8d32e8d90013d2fb1c5ace93a108b03a0e2",
		marketplace: "8db924578e2b6d9b36e22880d64b59fa74ab6652da65f24a763b6695698edbaf",
	},
	"plugins/tasks/hailuo/1.5.0/plugin.js": {
		host:        "babfaf7138afe08ad56c49209f7f1939cc4f1109402c3aeee986410e073b4a0d",
		marketplace: "e19ca34b2382f41f289adb7ffa70dba40aae7af8688a24615f27014f54ea80b8",
	},
	"plugins/tasks/jimeng/1.2.0/plugin.js": {
		host:        "dd48d84cacb216736c235e9a6f8611c6765fda29c715bb53d0447b50af82434a",
		marketplace: "ca30e406dcfeea7af6d3cb3e17b9ee7fb1b6d24164ab657489435902d5909682",
	},
	"plugins/tasks/kling/1.2.1/plugin.js": {
		host:        "b2c26f78eee943e70f97d7be41aa48e7083102f6815665b19c7866c171a19f71",
		marketplace: "050cb857bea1b03141ab2053e7d963a679217f5b32af5032604f2d3ec6c72097",
	},
	"plugins/tasks/sora/1.1.0/plugin.js": {
		host:        "7c3289b800f1e340d05a68e91d86d70b41e6472ce4389469937dbbdfdad4a971",
		marketplace: "0ffd66fdf389c7eff407dede145da9409b185c248e89e93e686c97ac3ba15c4e",
	},
	"plugins/tasks/vidu/1.2.1/plugin.js": {
		host:        "cca872cad4db77c6c85440c79db91d7bdb89848ff1afc6e18bd5a5bd46421162",
		marketplace: "55aedaea747f4da1032fafd8f38d0dfca711f4aae52c83a90f6fddf827f30c28",
	},
	// Explicit runtime TextEncoder and optional catch bindings.
	"plugins/tasks/content-moderation/1.0.0/plugin.js": {
		host:        "9169dd58a67515542046f1e4ab4e6db9a4c24ffe4341fda55e00c4b916b56b4f",
		marketplace: "898ccc77ca26668d9a8eb970894ab9ddbb32ec17aa5721becab67f39f890df0e",
	},
	"plugins/tasks/request-filter/1.0.0/plugin.js": {
		host:        "069d88c66417018a05f2ed6e6e8e70cabcc51788fbe9d393f8f5b5629b0c727f",
		marketplace: "db47c87a60f813cdeb2d4fbf7b933fc1424fa5b62ff6a85fcdfa58323b0bdb17",
	},
	"plugins/tasks/request-redact/1.0.0/plugin.js": {
		host:        "1302482468b9da8cdcf84ae10366eb4559ab1e570e82456738ce536d6515679b",
		marketplace: "4edd19826e51b19a612d749d9d8ff116e902174f8d47b4ee10c5696d39410d0a",
	},
	// xAI also drops a trailing argument comma.
	"plugins/tasks/xai/1.2.0/plugin.js": {
		host:        "a691b7d7d5167a41ed57829fd92183218940f70d51a5cbae582bccb613cbef84",
		marketplace: "74aa8a13b63f6a9130372bcd6b26aa3cf20e2b01019973315d454666ed915ce4",
	},
	// Kasi removes numberOfVideos and forces sampleCount=1 for Veo.
	"plugins/tasks/google/1.2.0/plugin.js": {
		host:        "f746a2d1b5935bd2df2492f75b6c38c0e874698904d03ee2043cbe70d9d670f3",
		marketplace: "deb68290adbda09cf98314260df661439e35d8bd912ec42cd475dab714d00179",
	},
	// Vertex Omni retains duration-based prices and validates completion
	// counts before replacing the reserved quota.
	"plugins/tasks/vertex-ai/1.3.1/plugin.js": {
		host:        "6e7d9fb348777eded4574de63537ec82c769e754c250a522131393eedbc197a3",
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
