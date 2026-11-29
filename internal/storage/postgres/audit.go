package postgres

import (
	"errors"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// AppendAudit numbers r one past the ledger's last record. Every Transact
// holds the writer lock, so that number is never taken twice and the ledger
// has no gaps; a rolled-back append takes its number with it.
func (t *transaction) AppendAudit(r domain.AuditRecord) (domain.AuditRecord, error) {
	if !t.live {
		return domain.AuditRecord{}, storage.ErrInvalid
	}
	var last uint64
	var prev string
	tail, err := read[domain.AuditRecord](t, "SELECT record FROM audit ORDER BY sequence DESC LIMIT 1")
	switch {
	case errors.Is(err, storage.ErrNotFound):
	case err != nil:
		return domain.AuditRecord{}, err
	default:
		last, prev = tail.Sequence, tail.Hash
	}
	sealed, ok := domain.SealAudit(r, last, prev, t.now)
	if !ok {
		return domain.AuditRecord{}, storage.ErrInvalid
	}
	b, err := encode(sealed)
	if err != nil {
		return domain.AuditRecord{}, err
	}
	if _, err = t.exec("INSERT INTO audit(sequence,record) VALUES($1,$2)", int64(sealed.Sequence), b); err != nil {
		return domain.AuditRecord{}, err
	}
	return sealed, nil
}

func (t *transaction) AuditRecords(after uint64, limit int) ([]domain.AuditRecord, error) {
	if !t.live {
		return nil, storage.ErrInvalid
	}
	if after > maxSequence {
		return []domain.AuditRecord{}, nil
	}
	return list[domain.AuditRecord](t, "SELECT record FROM audit WHERE sequence>$1 ORDER BY sequence LIMIT $2", int64(after), limitArg(limit))
}
