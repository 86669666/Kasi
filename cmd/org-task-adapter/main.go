// Command org-task-adapter is a standalone receipt authority for the
// text-report/v1 reference channel. All workers must tunnel their loopback
// endpoint to one authority with the same private, persistent directory.
// Provision a 0600 config and a 0700 directory containing a namespace file
// with the exact namespace (no newline). Never recreate a missing volume.
package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
)

type config struct {
	Directory, Namespace, Token, SigningSeed string
	Port                                     int
}
type authority struct {
	dir              *os.Root
	namespace, token string
	key              ed25519.PrivateKey
}
type decision struct {
	Request   string
	Receipt   service.OrganizationTaskLookupResult
	Rejection *model.OrganizationTaskRejection
	Result    service.OrganizationTaskOutcome
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: org-task-adapter PRIVATE_CONFIG")
		os.Exit(2)
	}
	if run(os.Args[1]) != nil {
		fmt.Fprintln(os.Stderr, "task adapter configuration or listener unavailable")
		os.Exit(1)
	}
}

func run(path string) error {
	invalid := errors.New("invalid configuration")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 8192 {
		return invalid
	}
	data, err := os.ReadFile(path)
	var c config
	if err != nil || common.ValidateStrictJSONObject(data) != nil || common.Unmarshal(data, &c) != nil || !filepath.IsAbs(c.Directory) || c.Port < 1 || c.Port > 65535 || len(c.Token) < 32 || len(c.Token) > 512 || len(c.Namespace) < 1 || len(c.Namespace) > 128 || strings.ContainsFunc(c.Token+c.Namespace, func(r rune) bool { return r < '!' || r > '~' }) {
		return invalid
	}
	seed, err := hex.DecodeString(c.SigningSeed)
	if err != nil || len(seed) != ed25519.SeedSize {
		return invalid
	}
	info, err = os.Lstat(c.Directory)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return invalid
	}
	dir, err := os.OpenRoot(c.Directory)
	if err != nil {
		return err
	}
	defer dir.Close()
	marker, err := dir.ReadFile("namespace")
	if err != nil || string(marker) != c.Namespace {
		return invalid
	}
	a := authority{dir, c.Namespace, c.Token, ed25519.NewKeyFromSeed(seed)}
	server := http.Server{Addr: "127.0.0.1:" + strconv.Itoa(c.Port), Handler: &a, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192}
	return server.ListenAndServe()
}

func (a *authority) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != "POST" || len(r.Header.Values("Authorization")) != 1 || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+a.token)) != 1 {
		w.WriteHeader(403)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32768))
	var env struct {
		Namespace string
		Input     common.RawMessage
	}
	if err != nil || common.ValidateStrictJSONObject(body) != nil || common.Unmarshal(body, &env) != nil || env.Namespace != a.namespace {
		w.WriteHeader(400)
		return
	}
	result := a.handle(r.URL.Path, env.Input)
	if result == nil {
		w.WriteHeader(409)
		return
	}
	b, err := common.Marshal(map[string]any{"namespace": a.namespace, "result": result})
	if err != nil {
		w.WriteHeader(500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
}

func (a *authority) handle(path string, raw []byte) any {
	var in service.OrganizationWalletSyncDispatch
	var query service.OrganizationTaskQuery
	if common.Unmarshal(raw, &query) != nil || query.ChargeID <= 0 {
		return nil
	}
	name := strconv.FormatInt(query.ChargeID, 10) + ".json"
	var digest string
	if path == "/submit" {
		if common.Unmarshal(raw, &in) != nil || in.Model != "text-report/v1" || in.MaxUnits < 1 || in.Text == "" || len(in.Text) > 4096 || len(in.BindingHash) != 64 {
			return nil
		}
		if _, err := hex.DecodeString(in.BindingHash); err != nil {
			return nil
		}
		data, err := common.Marshal(in)
		if err != nil {
			return nil
		}
		hash := sha256.Sum256(data)
		digest = hex.EncodeToString(hash[:])
		if _, err = a.dir.Stat(name); errors.Is(err, os.ErrNotExist) {
			if err = a.publish(name, a.decide(in, digest)); err != nil {
				return nil
			}
		}
	}
	record, err := a.dir.ReadFile(name)
	if err != nil || len(record) <= sha256.Size {
		return nil
	}
	data := record[sha256.Size:]
	checksum := sha256.Sum256(data)
	if subtle.ConstantTimeCompare(record[:sha256.Size], checksum[:]) != 1 {
		return nil
	}
	// A concurrent lookup may see the link before its creator has synced it.
	dir, err := a.dir.Open(".")
	if err != nil {
		return nil
	}
	defer dir.Close()
	if dir.Sync() != nil {
		return nil
	}
	var d decision
	if common.Unmarshal(data, &d) != nil || d.Receipt.ChargeID != query.ChargeID {
		return nil
	}
	switch path {
	case "/submit":
		if digest == d.Request && d.Rejection == nil {
			return service.OrganizationTaskAcceptance{ChargeID: query.ChargeID, UpstreamID: d.Receipt.UpstreamID}
		}
	case "/lookup":
		if d.Rejection != nil {
			return d.Rejection
		}
		return d.Receipt
	case "/poll":
		if d.Rejection == nil && query.UpstreamID != "" && query.UpstreamID == d.Receipt.UpstreamID {
			return d.Result
		}
	}
	return nil
}

// This local channel has no external side effects. One unit per started
// 256 Unicode characters. Over-budget input is rejected before admission.
func (a *authority) decide(in service.OrganizationWalletSyncDispatch, digest string) decision {
	d := decision{Request: digest, Receipt: service.OrganizationTaskLookupResult{ChargeID: in.ChargeID, BindingHash: in.BindingHash}}
	chars := utf8.RuneCountInString(in.Text)
	units := int64((chars + 255) / 256)
	if units > in.MaxUnits {
		p := model.OrganizationTaskRejection{Outcome: "confirmed-not-accepted", ChargeID: in.ChargeID, BindingHash: in.BindingHash, DecisionID: digest, DecidedAt: time.Now().Unix(), Final: true}
		message, err := p.SigningMessage(a.namespace)
		if err == nil {
			p.Signature = hex.EncodeToString(ed25519.Sign(a.key, message))
		}
		d.Rejection = &p
		return d
	}
	d.Receipt.UpstreamID = "report-" + digest
	d.Receipt.Matches = 1
	d.Result = service.OrganizationTaskOutcome{ChargeID: in.ChargeID, UpstreamID: d.Receipt.UpstreamID, Terminal: true, Units: &units, Artifact: fmt.Appendf(nil, "characters=%d bytes=%d", chars, len(in.Text))}
	return d
}

// Link publishes a complete record without overwriting a concurrent winner.
// A lost acknowledgement is recovered only from the original record.
func (a *authority) publish(name string, d decision) error {
	data, err := common.Marshal(d)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(a.dir.Name(), ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	checksum := sha256.Sum256(data)
	_, err = tmp.Write(append(checksum[:], data...))
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err != nil || closeErr != nil {
		return errors.Join(err, closeErr)
	}
	if err = a.dir.Link(filepath.Base(tmp.Name()), name); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}
