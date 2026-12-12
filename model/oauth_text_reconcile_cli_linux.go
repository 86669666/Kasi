//go:build linux

package model

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"syscall"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// RunOAuthTextReconcile is an offline PostgreSQL administration entry. It
// obtains its authority from OS custody and never starts the gateway.
func RunOAuthTextReconcile(args []string, out io.Writer) int {
	flags := flag.NewFlagSet("oauth-text-reconcile", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	journalPath := flags.String("journal", "", "protected READY birth journal")
	ref := flags.String("ref", "", "single charge reference")
	approvalPath := flags.String("approval", "", "root-owned single-charge approval file")
	evidence := flags.String("evidence", "", "protected personal delivery evidence")
	gateway := flags.String("gateway-role", "", "existing application database role")
	if len(args) == 0 || flags.Parse(args[1:]) != nil || flags.NArg() != 0 || (args[0] == "personal-resolve") != (*evidence != "") || !validOAuthTextReconcileArgs(args[0], *ref, *approvalPath, *gateway) {
		fmt.Fprintln(out, "oauth-text-reconcile inspect|prepare|cancel-reserved|personal-inspect|personal-prepare|personal-resolve --journal ... [--ref ...] [--gateway-role ...] [--approval ...] [--evidence ...]")
		return 2
	}
	if err := runOAuthTextReconcile(args[0], *journalPath, *ref, *approvalPath, *evidence, *gateway, out); err != nil {
		fmt.Fprintln(out, "oauth-text-reconcile refused")
		return 1
	}
	return 0
}

func validOAuthTextReconcileArgs(mode, ref, approval, gateway string) bool {
	switch mode {
	case "inspect", "personal-inspect":
		return oauthDerivedDigest(ref) && approval == "" && gateway == ""
	case "prepare", "personal-prepare":
		return ref == "" && approval == "" && bootstrapName.MatchString(gateway)
	case "cancel-reserved", "personal-resolve":
		return oauthDerivedDigest(ref) && approval != "" && bootstrapName.MatchString(gateway)
	default:
		return false
	}
}

func runOAuthTextReconcile(mode, journalPath, ref, approvalPath, evidencePath, gateway string, out io.Writer) error {
	if os.Geteuid() != 0 {
		return ErrOAuthTextCharge
	}
	journal, err := readOAuthBirthJournal(journalPath, false)
	if err != nil || journal.Engine != "postgres" || journal.Phase != "READY" || !bootstrapName.MatchString(journal.Target) {
		return ErrOAuthTextCharge
	}
	var approval oauthTextCancellationApproval
	if mode == "cancel-reserved" || mode == "personal-resolve" {
		approval, err = readOAuthTextCancellationApproval(approvalPath, mode == "personal-resolve")
		if err != nil || approval.Ref != ref || approval.DatabaseSeal != journal.HistorySeal {
			return ErrOAuthTextCharge
		}
	}

	dsn, endpoint, err := oauthBootstrapDSN("postgres", os.Getenv("OAUTH_TEXT_RECONCILE_DSN"), journal.Target)
	if err != nil || endpoint != journal.Endpoint {
		return ErrOAuthTextCharge
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return ErrOAuthTextCharge
	}
	q := u.Query()
	for key, values := range q {
		if (key != "host" && key != "port" && key != "sslmode") || len(values) != 1 {
			return ErrOAuthTextCharge
		}
	}
	if q.Get("sslmode") != "disable" || os.Getenv("PGSERVICE") != "" || os.Getenv("PGSERVICEFILE") != "" || os.Getenv("PGOPTIONS") != "" {
		return ErrOAuthTextCharge
	}
	pg, err := pgx.ParseConfig(dsn)
	if err != nil || pg.Host != q.Get("host") || pg.Database != journal.Target || pg.TLSConfig != nil || len(pg.Fallbacks) != 0 {
		return ErrOAuthTextCharge
	}
	port := q.Get("port")
	if port == "" {
		port = "5432"
	}
	if strconv.Itoa(int(pg.Port)) != port {
		return ErrOAuthTextCharge
	}
	pg.ConnectTimeout = 5 * time.Second
	pg.RuntimeParams = map[string]string{"search_path": "public"}
	conn := stdlib.OpenDB(*pg)
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: conn, PreferSimpleProtocol: true}),
		&gorm.Config{DisableAutomaticPing: true, Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return ErrOAuthTextCharge
	}
	db = db.WithContext(ctx)
	old := common.MainDatabaseType()
	common.SetMainDatabaseType(common.DatabaseTypePostgreSQL)
	defer common.SetMainDatabaseType(old)
	if mode == "personal-inspect" || mode == "personal-prepare" || mode == "personal-resolve" {
		return runPersonalReconcile(db, journal, mode, ref, gateway, approval, evidencePath, out)
	}
	if mode == "inspect" {
		return db.Transaction(func(tx *gorm.DB) error {
			if err := validateOAuthBirth(tx, journal, true); err != nil {
				return err
			}
			charge, err := readOAuthDerivedTextCharge(ctx, tx, ref)
			if err != nil {
				return err
			}
			return writeOAuthTextReconcileJSON(out, map[string]any{"ref": charge.Ref, "fingerprint": charge.Fingerprint,
				"version": charge.Version, "reserve": charge.Reserve, "state": charge.State, "actual": charge.Actual,
				"claim_at": charge.ClaimAt, "send_deadline": charge.SendDeadline, "database_seal": journal.HistorySeal})
		}, &sql.TxOptions{ReadOnly: true})
	}
	if err := validateOAuthBirth(db, journal, true); err != nil {
		return err
	}
	if mode == "prepare" {
		err := db.Transaction(func(tx *gorm.DB) error {
			if err := tx.AutoMigrate(&oauthTextCancellation{}); err != nil {
				return err
			}
			return checkOAuthTextCancellationStore(tx, gateway)
		})
		if err == nil {
			fmt.Fprintln(out, "oauth-text reconciliation store prepared")
		}
		return err
	}
	if err := checkOAuthTextCancellationStore(db, gateway); err != nil {
		return err
	}
	result, err := cancelReservedOAuthText(ctx, db, approval)
	if err != nil {
		return err
	}
	return writeOAuthTextReconcileJSON(out, result)
}

func writeOAuthTextReconcileJSON(out io.Writer, value any) error {
	raw, err := common.Marshal(value)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(raw))
	return err
}

func checkOAuthTextCancellationStore(db *gorm.DB, gateway string) error {
	return checkOfflineProofStore(db, gateway, "public.oauth_text_cancellations")
}
func checkOfflineProofStore(db *gorm.DB, gateway, table string) error {
	var safe bool
	err := db.Raw(`SELECT EXISTS (
		SELECT 1 FROM pg_catalog.pg_roles r, pg_catalog.pg_class c, pg_catalog.pg_database d, pg_catalog.pg_namespace n
		WHERE r.rolname = ? AND r.rolcanlogin AND NOT r.rolsuper AND NOT r.rolcreaterole AND NOT r.rolbypassrls
		AND c.oid = to_regclass(?) AND c.relkind = 'r'
		AND c.relowner = (SELECT oid FROM pg_catalog.pg_roles WHERE rolname = current_user)
		AND d.datname = current_database() AND n.oid = c.relnamespace
		AND NOT pg_catalog.pg_has_role(r.oid, c.relowner, 'MEMBER')
		AND NOT pg_catalog.pg_has_role(r.oid, d.datdba, 'MEMBER')
		AND NOT pg_catalog.pg_has_role(r.oid, n.nspowner, 'MEMBER')
		AND NOT EXISTS (
			SELECT 1 FROM pg_catalog.pg_roles reachable
			WHERE (reachable.oid = r.oid OR pg_catalog.pg_has_role(r.oid, reachable.oid, 'MEMBER'))
			AND (reachable.rolsuper OR reachable.rolcreaterole OR reachable.rolbypassrls
				OR reachable.rolname = 'pg_write_all_data'
				OR pg_catalog.has_table_privilege(reachable.oid, c.oid, 'INSERT,UPDATE,DELETE,TRUNCATE,TRIGGER')
				OR pg_catalog.has_any_column_privilege(reachable.oid, c.oid, 'INSERT,UPDATE'))))`, gateway, table).Row().Scan(&safe)
	if err != nil || !safe {
		return ErrOAuthTextCharge
	}
	return nil
}

func readReconcileFile(path string) ([]byte, error) {
	if oauthProtectedPath(path, false) != nil {
		return nil, ErrOAuthTextCharge
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, ErrOAuthTextCharge
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 4096 {
		return nil, ErrOAuthTextCharge
	}
	ownership, ok := info.Sys().(*syscall.Stat_t)
	if !ok || ownership.Uid != 0 || ownership.Nlink != 1 {
		return nil, ErrOAuthTextCharge
	}
	raw, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil || len(raw) > 4096 {
		return nil, ErrOAuthTextCharge
	}
	return raw, nil
}

func readOAuthTextCancellationApproval(path string, personal bool) (oauthTextCancellationApproval, error) {
	var a oauthTextCancellationApproval
	raw, err := readReconcileFile(path)
	if err != nil {
		return a, err
	}
	fields, err := common.DecodeRawJSONObject(raw)
	if err != nil || len(fields) != 9 {
		return a, ErrOAuthTextCharge
	}
	for _, key := range []string{"action", "database_seal", "ref", "fingerprint", "version", "reserve", "evidence_sha256", "approved_by", "executed_by"} {
		if _, ok := fields[key]; !ok {
			return a, ErrOAuthTextCharge
		}
	}
	if common.Unmarshal(raw, &a) != nil || (!personal && !a.valid()) || (personal && (!a.validFields() || (a.Action != "personal_settle" && a.Action != "personal_refund"))) {
		return a, ErrOAuthTextCharge
	}
	return a, nil
}

func runPersonalReconcile(db *gorm.DB, j *oauthBirthJournal, mode, ref, gateway string, a oauthTextCancellationApproval, evidencePath string, out io.Writer) error {
	var evidence []byte
	if mode == "personal-resolve" {
		var err error
		evidence, err = readReconcileFile(evidencePath)
		if err != nil {
			return err
		}
	}
	result := map[string]any{"mode": mode, "ref": ref}
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := validateOAuthBirth(tx, j, true); err != nil {
			return err
		}
		if mode == "personal-inspect" {
			var row PersonalInferenceCharge
			if err := tx.Where("ref = ?", ref).Take(&row).Error; err != nil {
				return err
			}
			fp, err := row.fingerprint()
			if err != nil {
				return err
			}
			result["database_seal"], result["fingerprint"], result["version"], result["reserve"], result["state"] = j.HistorySeal, fp, row.Version, row.Amount, row.State
			return nil
		}
		if mode == "personal-prepare" {
			if err := tx.AutoMigrate(&personalResolution{}); err != nil {
				return err
			}
		}
		if err := checkOfflineProofStore(tx, gateway, "public.personal_resolutions"); err != nil {
			return err
		}
		var safe bool
		if err := tx.Raw(`SELECT
    (SELECT count(*) FROM pg_catalog.pg_index i
     JOIN pg_catalog.pg_attribute a ON a.attrelid=i.indrelid AND a.attnum=i.indkey[0]
     WHERE i.indrelid IN ('public.personal_resolutions'::regclass,'public.personal_inference_charges'::regclass)
     AND i.indisprimary AND i.indisvalid AND i.indnatts=1 AND a.attname='ref')=2
    AND has_table_privilege(?, 'public.personal_inference_charges','SELECT')
    AND has_table_privilege(?, 'public.personal_inference_charges','UPDATE')
    AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid() AND usename IS NOT NULL)`, gateway, gateway).Row().Scan(&safe); err != nil || !safe {
			return ErrPersonalChargeConflict
		}
		if mode == "personal-prepare" {
			return nil
		}
		if mode != "personal-resolve" || a.Ref != ref {
			return ErrPersonalChargeConflict
		}
		return resolvePersonalCharge(tx, a, evidence, j.HistorySeal, gateway)
	}, &sql.TxOptions{ReadOnly: mode == "personal-inspect"})
	if err != nil {
		return err
	}
	return writeOAuthTextReconcileJSON(out, result)
}
