package management

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"slices"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/storage"
)

// admissionDefaultMigrated marks a store whose committed generation holds no
// implicit admission_limit: it has been through dropImplicitDefaults, or a
// version without the default published it (publishLocked), so a 10 in it is
// the operator's and is kept. reconcileDefaultMigrated is the same mark for
// an implicit reconcile_seconds of 900.
const (
	admissionDefaultMigrated = "migrated/admission-limit-default"
	reconcileDefaultMigrated = "migrated/reconcile-seconds-default"
)

// AuditActionAdmissionDefault and AuditActionReconcileDefault are the audit
// Actions of the generation the host publishes to drop an admission_limit or
// reconcile_seconds default nobody chose.
const (
	AuditActionAdmissionDefault = "core.config.admission_default_dropped"
	AuditActionReconcileDefault = "core.config.reconcile_default_dropped"
)

// dropImplicitDefaults runs once per store, after OpenConfig has the
// committed generation. Two settings were once written into every normalized
// generation, chosen or not, and what they hold now means the operator chose
// it. When the committed generation carries one nobody chose, the host
// publishes the same config without it as the next generation, through the
// ordinary publish, with an audit record of its own (actor host:open-conduit,
// via upgrade) naming both generations and their hashes. Stored generations
// are never rewritten, so each one still matches the audit record that
// applied it.
//
// admission_limit defaulted to 10 until it was enforced (#706): it had no
// effect, and config check said to remove it. It has no default now, so a 10
// would cap every scope after an upgrade. Any other value is what the
// operator wrote, and it stays.
//
// reconcile_seconds defaulted to 900, which took effect, so a 900 may well be
// the operator's (#1350). Only the config file can say: the 900 goes when the
// committed generation without it is exactly what the file says, and stays
// when the file writes it, has other edits waiting, or can't be read.
func (c *ConfigService) dropImplicitDefaults(ctx context.Context) error {
	done := map[string]bool{}
	if err := storage.View(ctx, c.store, c.now(), func(tx storage.Tx) error {
		for _, mark := range []string{admissionDefaultMigrated, reconcileDefaultMigrated} {
			_, err := tx.Get(configNamespace, mark)
			if err != nil && !errors.Is(err, storage.ErrNotFound) {
				return err
			}
			done[mark] = err == nil
		}
		return nil
	}); err != nil || done[admissionDefaultMigrated] && done[reconcileDefaultMigrated] {
		return err
	}
	current, generation := c.Current()
	next := current
	reasons := map[string]string{} // by audit Action
	if !done[admissionDefaultMigrated] {
		if s := c.withoutSetting(next, "admission_limit", "10"); s != nil {
			next, reasons[AuditActionAdmissionDefault] = s, "settings.admission_limit 10 was the unenforced default; it has no default now"
		}
	}
	if !done[reconcileDefaultMigrated] {
		if s := c.withoutSetting(next, "reconcile_seconds", "900"); s != nil && c.onDisk(s) {
			next, reasons[AuditActionReconcileDefault] = s, "settings.reconcile_seconds 900 was the default and the config file doesn't set it; only a value the operator sets is stored now"
		}
	}
	if len(reasons) == 0 {
		return c.store.Transact(ctx, storage.Guard{Now: c.now()}, markDefaultsMigrated)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.publishLocked(ctx, next, generation, func(tx storage.Tx, published uint64, hash string) error {
		for _, action := range slices.Sorted(maps.Keys(reasons)) {
			if _, err := tx.AppendAudit(domain.AuditRecord{Actor: "host:open-conduit", Via: "upgrade", Action: action, Target: "config/generation", Outcome: domain.AuditOK, Detail: map[string]string{
				"generation": u64(published), "hash": hash, "from_generation": u64(generation), "from_hash": current.Hash,
				"reason": reasons[action],
			}}); err != nil {
				return err
			}
		}
		return nil
	})
}

// markDefaultsMigrated records that the committed generation holds only what
// the operator chose.
func markDefaultsMigrated(tx storage.Tx) error {
	for _, mark := range []string{admissionDefaultMigrated, reconcileDefaultMigrated} {
		if err := tx.Put(configNamespace, mark, []byte("true")); err != nil {
			return err
		}
	}
	return nil
}

// onDisk reports whether s is what the config file says or, with no file, the
// default configuration.
func (c *ConfigService) onDisk(s *config.Snapshot) bool {
	data, err := config.ReadFile(c.path)
	if errors.Is(err, fs.ErrNotExist) {
		return c.defaultHash != "" && s.Hash == c.defaultHash
	}
	if err != nil {
		return false
	}
	file, err := c.Validate(data)
	return err == nil && file.Hash == s.Hash
}

// withoutSetting is a generation without one of its settings when that is
// value, or nil.
func (c *ConfigService) withoutSetting(s *config.Snapshot, name, value string) *config.Snapshot {
	if s == nil {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(s.Normalized))
	d.UseNumber()
	var doc map[string]any
	if err := d.Decode(&doc); err != nil {
		return nil
	}
	settings, _ := doc["settings"].(map[string]any)
	if n, ok := settings[name].(json.Number); !ok || n.String() != value {
		return nil
	}
	delete(settings, name)
	text, err := json.Marshal(doc)
	if err != nil {
		return nil
	}
	out, err := config.ValidateStored(text, c.registry)
	if err != nil {
		return nil
	}
	return out
}
