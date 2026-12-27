package postgres

import (
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// args collects a statement's arguments, numbering their placeholders.
type args []any

// add appends v and returns its placeholder.
func (a *args) add(v any) string {
	*a = append(*a, v)
	return "$" + strconv.Itoa(len(*a))
}

// A Work query (storage.WorkQuery) reads through the works table's columns
// and their indexes: each filter, order and facet has a column, kept beside
// the record by writeWork. Times are Unix nanoseconds, so they order exactly
// as storage.WorkKey does, whatever the zone they were written in.

// workWhere is q's filters as a condition on works, adding its arguments.
func workWhere(q storage.WorkQuery, a *args) string {
	conds := []string{"TRUE"}
	if len(q.States) > 0 {
		conds = append(conds, "state=ANY("+a.add(ids(q.States))+")")
	}
	if q.ScopeID != "" {
		conds = append(conds, "scope_id="+a.add(string(q.ScopeID)))
	}
	if q.Within != nil {
		if len(q.Within) == 0 {
			conds = append(conds, "FALSE")
		} else {
			conds = append(conds, "scope_id=ANY("+a.add(ids(q.Within))+")")
		}
	}
	if q.Key != "" {
		conds = append(conds, "id IN (SELECT work_id FROM correlations WHERE "+underKey("correlations", "source", "external_id", q.Key, a)+")")
	}
	if p := q.KeyPrefix; p != (domain.CorrelationKey{}) {
		owners := "SELECT work_id FROM correlations WHERE source=" + a.add(p.Source) + " AND external_id>=" + a.add(p.ExternalID)
		if end, ok := textPrefixEnd(p.ExternalID); ok {
			owners += " AND external_id<" + a.add(end)
		}
		conds = append(conds, "id IN ("+owners+")")
	}
	if q.Kind != "" {
		conds = append(conds, "kind="+a.add(q.Kind))
	}
	if q.ParentID != "" {
		conds = append(conds, "parent_id="+a.add(string(q.ParentID)))
	}
	if len(q.Sources) > 0 {
		conds = append(conds, "source=ANY("+a.add(q.Sources)+")")
	}
	if q.Executor != "" {
		conds = append(conds, "executor="+a.add(q.Executor))
	}
	if !q.UpdatedSince.IsZero() {
		conds = append(conds, "updated_at>="+a.add(q.UpdatedSince.UnixNano()))
	}
	return strings.Join(conds, " AND ")
}

// textPrefixEnd is storage.PrefixEnd for a text column, whose bounds the
// server takes only as valid text: UTF-8 orders as its runes do, so it is the
// prefix with its last rune that has a next one replaced by that.
func textPrefixEnd(prefix string) (end string, ok bool) {
	runes := []rune(prefix)
	for i := len(runes) - 1; i >= 0; i-- {
		if next := runes[i] + 1; next == 0xd800 { // Surrogates aren't text.
			return string(append(runes[:i], 0xe000)), true
		} else if next <= utf8.MaxRune {
			return string(append(runes[:i], next)), true
		}
	}
	return "", false
}

func (t *transaction) QueryWorks(q storage.WorkQuery) ([]domain.Work, error) {
	if !q.Order.Valid() {
		return nil, storage.ErrInvalid
	}
	key := "created_at"
	if q.Order == storage.WorkUpdated || q.Order == storage.WorkUpdatedDesc {
		key = "updated_at"
	}
	dir, cmp := "ASC", ">"
	if q.Order.Descending() {
		dir, cmp = "DESC", "<"
	}
	var a args
	where := workWhere(q, &a)
	if q.After != nil {
		where += " AND (" + key + ",id)" + cmp + "(" + a.add(q.After.At.UnixNano()) + "," + a.add(string(q.After.ID)) + ")"
	}
	return list[domain.Work](t, "SELECT record FROM works WHERE "+where+" ORDER BY "+key+" "+dir+", id "+dir+" LIMIT "+a.add(limitArg(q.Limit)), a...)
}

func (t *transaction) CountWorks(q storage.WorkQuery) (int, error) {
	var a args
	var n int64
	err := t.queryRow("SELECT count(*) FROM works WHERE "+workWhere(q, &a), a...).Scan(&n)
	return int(n), err
}

// WorkFacets counts the Work q selects and reads the distinct scopes,
// sources and executors among them, each sorted.
func (t *transaction) WorkFacets(q storage.WorkQuery) (storage.WorkFacets, error) {
	f := storage.WorkFacets{ScopeIDs: []domain.ID{}, Sources: []string{}, Executors: []string{}}
	var err error
	if f.Count, err = t.CountWorks(q); err != nil || f.Count == 0 {
		return f, err
	}
	var a args
	where := workWhere(q, &a)
	scopes, err := t.strings("SELECT DISTINCT scope_id FROM works WHERE "+where+" ORDER BY scope_id", a...)
	if err != nil {
		return f, err
	}
	for _, s := range scopes {
		f.ScopeIDs = append(f.ScopeIDs, domain.ID(s))
	}
	if f.Sources, err = t.strings("SELECT DISTINCT source FROM works WHERE "+where+" ORDER BY source", a...); err != nil {
		return f, err
	}
	f.Executors, err = t.strings("SELECT DISTINCT executor FROM works WHERE "+where+" AND executor<>'' ORDER BY executor", a...)
	return f, err
}

func (t *transaction) PublishFinishedArtifacts(id domain.ID, refs []domain.ArtifactRef) error {
	x, err := t.Execution(id)
	if err != nil {
		return err
	}
	if !x.State.Terminal() {
		return storage.ErrInvalid
	}
	x, changed, err := storage.PublishedArtifacts(x, refs)
	if err != nil || !changed {
		return err
	}
	x.Revision++
	x.UpdatedAt = t.now
	return t.writeExecution(x, true)
}

func (t *transaction) SetExecutionExecutor(id domain.ID, executor string) error {
	x, err := t.Execution(id)
	if err != nil {
		return err
	}
	if executor == "" {
		return storage.ErrInvalid
	}
	if x.Executor != "" {
		if x.Executor == executor {
			return nil
		}
		return storage.ErrConflict
	}
	x.Executor = executor
	if err = t.writeExecution(x, true); err != nil {
		return err
	}
	var latest int64
	if err = t.queryRow("SELECT max(attempt) FROM executions WHERE work_id=$1", string(x.WorkID)).Scan(&latest); err != nil {
		return err
	}
	if int64(x.Attempt) != latest {
		return nil
	}
	w, err := t.Work(x.WorkID)
	if err != nil {
		return err
	}
	return t.setLatestExecutor(w, executor)
}

func (t *transaction) ArtifactHolders(id string) ([]domain.ID, error) {
	if id == "" {
		return nil, storage.ErrInvalid
	}
	holders, err := t.strings("SELECT execution_id FROM execution_artifacts WHERE artifact_id=$1 ORDER BY execution_id", id)
	if err != nil {
		return nil, err
	}
	out := make([]domain.ID, len(holders))
	for i, h := range holders {
		out[i] = domain.ID(h)
	}
	return out, nil
}

func (t *transaction) ReferencedArtifacts(ids []string) ([]string, error) {
	if err := storage.ValidReferenceQuery(ids); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []string{}, nil
	}
	return t.strings("SELECT DISTINCT artifact_id FROM execution_artifacts WHERE artifact_id=ANY($1) ORDER BY artifact_id", ids)
}
