package githubtest

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// GitHub's merge queue, as it was seen to answer by projects that have used
// it (kasofsk/chuggy#1272 quotes what GitHub said), and as its GraphQL schema
// describes it. What nobody has written down is marked as assumed.

// QueueRemoval is one time a PR left its merge queue. GitHub's reasons are
// free text; the ones seen are merged (it landed), manual, failed_checks,
// checks_timed_out and merge_conflict.
type QueueRemoval struct {
	At     time.Time
	Reason string
}

// SetMergeQueue turns branch's merge queue on or off.
func (s *Server) SetMergeQueue(branch string, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mergeQueues == nil {
		s.mergeQueues = map[string]bool{}
	}
	s.mergeQueues[branch] = on
}

// RefuseMergeQueue makes adding a PR to a merge queue and taking it out
// forbidden, as for a connection without the permissions it needs.
func (s *Server) RefuseMergeQueue() { s.mu.Lock(); s.refuseQueue = true; s.mu.Unlock() }

// WithoutMergeQueues makes this a GitHub from before merge queues, whose
// GraphQL has none of their fields.
func (s *Server) WithoutMergeQueues() { s.mu.Lock(); s.noQueues = true; s.mu.Unlock() }

// QueuePull adds a PR to its base branch's merge queue, as a person would.
func (s *Server) QueuePull(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.tick()
	s.pulls[n].QueuedAt = &t
	s.issue(n).Updated = t
}

// LandQueued has the merge queue merge a PR. GitHub records that as the PR
// leaving the queue too.
func (s *Server) LandQueued(n int) {
	s.LeaveQueue(n, "merged")
	s.MergePull(n)
}

// LeaveQueue takes a PR out of its merge queue for a reason (failed_checks).
func (s *Server) LeaveQueue(n int, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pulls[n].QueuedAt == nil {
		panic(fmt.Sprintf("PR %d is not in a merge queue", n))
	}
	s.leaveQueue(n, reason)
}

func (s *Server) leaveQueue(n int, reason string) {
	p, t := s.pulls[n], s.tick()
	p.QueuedAt, p.LeftQueue = nil, append(p.LeftQueue, QueueRemoval{At: t, Reason: reason})
	s.issue(n).Updated = t
}

// queueOnly is what the REST merge call refuses a PR with whose base branch
// takes changes only through a merge queue, "" for any other branch.
func (s *Server) queueOnly(p *Pull) string {
	switch {
	case !s.mergeQueues[p.BaseRef]:
		return ""
	case p.QueuedAt != nil:
		return "Pull Request is in the merge queue."
	}
	return "Repository rule violations found\n\nChanges must be made through the merge queue\n\n"
}

// queueEntry is a queued PR's MergeQueueEntry, nil for one that isn't.
func (s *Server) queueEntry(p *Pull) any {
	if p.QueuedAt == nil {
		return nil
	}
	position := 1
	for _, other := range s.pulls {
		if other.BaseRef == p.BaseRef && other.QueuedAt != nil && other.QueuedAt.Before(*p.QueuedAt) {
			position++
		}
	}
	return map[string]any{"state": "QUEUED", "position": position, "enqueuedAt": ts(*p.QueuedAt)}
}

// queueGraphQL answers the merge queue's queries and mutations: data, or an
// error's kind and message; ok is false for any other query. Every refusal
// is an error in a 200, as the rest of GraphQL's are.
func (s *Server) queueGraphQL(query string, vars map[string]any) (data any, kind, msg string, ok bool) {
	reads := strings.Contains(query, "isMergeQueueEnabled")
	joins, leaves := strings.Contains(query, "enqueuePullRequest"), strings.Contains(query, "dequeuePullRequest")
	if !reads && !joins && !leaves {
		return nil, "", "", false
	}
	if s.noQueues {
		return nil, "", "Field 'isMergeQueueEnabled' doesn't exist on type 'PullRequest'", true
	}
	node := func(id any) (int, *Pull) {
		v, _ := id.(string)
		n, _ := strconv.Atoi(strings.TrimPrefix(v, "PR_"))
		return n, s.pulls[n]
	}
	if reads {
		ids, _ := vars["ids"].([]any)
		nodes := []any{}
		for _, id := range ids {
			n, p := node(id)
			if p == nil {
				return nil, "NOT_FOUND", fmt.Sprintf("Could not resolve to a node with the global id of '%v'", id), true
			}
			state := strings.ToUpper(s.issue(n).State)
			if p.MergedAt != nil {
				state = "MERGED"
			}
			left := []any{}
			if len(p.LeftQueue) > 0 {
				last := p.LeftQueue[len(p.LeftQueue)-1]
				left = append(left, map[string]any{"createdAt": ts(last.At), "reason": last.Reason})
			}
			nodes = append(nodes, map[string]any{"number": n, "state": state, "isMergeQueueEnabled": s.mergeQueues[p.BaseRef],
				"mergeQueueEntry": s.queueEntry(p), "timelineItems": map[string]any{"nodes": left}})
		}
		return map[string]any{"nodes": nodes}, "", "", true
	}
	n, p := node(vars["pr"])
	refuse := func(format string, args ...any) (any, string, string, bool) {
		return nil, "UNPROCESSABLE", fmt.Sprintf(format, args...), true
	}
	switch {
	case p == nil:
		return nil, "NOT_FOUND", fmt.Sprintf("Could not resolve to a node with the global id of '%v'", vars["pr"]), true
	case s.refuseQueue:
		s.refusedHeader()
		return nil, "FORBIDDEN", "Resource not accessible by integration", true
	case leaves && p.QueuedAt == nil:
		return refuse("Failed to remove PR from the merge queue")
	case leaves:
		entry := s.queueEntry(p)
		s.leaveQueue(n, "manual")
		return map[string]any{"dequeuePullRequest": map[string]any{"mergeQueueEntry": entry}}, "", "", true
	case !s.mergeQueues[p.BaseRef], s.issue(n).State != "open": // assumed
		return refuse("Failed to add PR to the merge queue")
	case p.QueuedAt != nil:
		return refuse("Pull request is already in the queue")
	}
	if head, _ := vars["head"].(string); head != p.HeadSHA {
		return refuse("Failed to add PR to the merge queue: expected head oid does not match the current head oid")
	}
	if state, why := s.mergeState(p); !slices.Contains([]string{"clean", "unstable"}, state) && !s.mergeRules[p.BaseRef].Bypass {
		return refuse("Pull request %s", why)
	}
	t := s.tick()
	p.QueuedAt, s.issue(n).Updated = &t, t
	return map[string]any{"enqueuePullRequest": map[string]any{"mergeQueueEntry": s.queueEntry(p)}}, "", "", true
}
