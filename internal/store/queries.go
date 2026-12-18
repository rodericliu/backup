package store

import (
	"context"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/rodericliu/backup/internal/api"
)

// JobFilter selects jobs (PRD J-2); zero fields match everything.
type JobFilter struct {
	HostID    int64
	ProjectID int64
	Project   string
	Type      api.JobType
	Statuses  []api.JobStatus
	From, To  time.Time // scheduled_at in [From, To)
	// FinishedFrom and FinishedTo select finished_at in [FinishedFrom,
	// FinishedTo).
	FinishedFrom, FinishedTo time.Time
	Page                     Page
}

func (f *JobFilter) where() *where {
	w := &where{}
	if f.HostID != 0 {
		w.add("host_id = ?", f.HostID)
	}
	if f.ProjectID != 0 {
		w.add("project_id = ?", f.ProjectID)
	}
	if f.Project != "" {
		w.add("project = ?", f.Project)
	}
	if f.Type != "" {
		w.add("type = ?", f.Type)
	}
	if len(f.Statuses) > 0 {
		s := make([]string, len(f.Statuses))
		for i, st := range f.Statuses {
			s[i] = string(st)
		}
		w.add("status = ANY(?)", s)
	}
	if !f.From.IsZero() {
		w.add("scheduled_at >= ?", f.From)
	}
	if !f.To.IsZero() {
		w.add("scheduled_at < ?", f.To)
	}
	if !f.FinishedFrom.IsZero() {
		w.add("finished_at >= ?", f.FinishedFrom)
	}
	if !f.FinishedTo.IsZero() {
		w.add("finished_at < ?", f.FinishedTo)
	}
	return w
}

func (s *Store) queryJobs(ctx context.Context, sql string, args ...any) ([]Job, error) {
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, dbError(err, "list jobs")
	}
	defer rows.Close()
	jobs := []Job{}
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, dbError(err, "scan job")
		}
		jobs = append(jobs, *j)
	}
	return jobs, dbError(rows.Err(), "list jobs")
}

// Jobs returns matching jobs, newest planned first, and the total count.
// Log tails are omitted; use Job for the details.
func (s *Store) Jobs(ctx context.Context, f JobFilter) ([]Job, int, error) {
	w := f.where()
	var total int
	if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM jobs"+w.String(), w.args...).Scan(&total); err != nil {
		return nil, 0, dbError(err, "count jobs")
	}
	cols := listJobColumns
	q := "SELECT " + cols + " FROM jobs" + w.String() + " ORDER BY scheduled_at DESC, id DESC LIMIT " + w.next(f.Page.limit()) +
		" OFFSET " + w.next(max(f.Page.Offset, 0))
	jobs, err := s.queryJobs(ctx, q, w.args...)
	return jobs, total, err
}

// listJobColumns is jobColumns without the log tail.
const listJobColumns = `id, host_id, coalesce(project_id, 0), project, type, chain_id, base_job_id, trigger, status, scheduled_at,
	started_at, finished_at, raw_size, compressed_size, from_lsn, to_lsn, slave_info, used_bitmap, error_code,
	error_message, '', path, updated_at`

// HostJobs returns a host's jobs planned in [from, to), oldest first.
func (s *Store) HostJobs(ctx context.Context, hostID int64, from, to time.Time) ([]Job, error) {
	return s.queryJobs(ctx, "SELECT "+listJobColumns+` FROM jobs WHERE host_id = $1 AND scheduled_at >= $2 AND scheduled_at < $3
		ORDER BY scheduled_at, id`, hostID, from, to)
}

// ChainJobs returns the jobs of chains, oldest first.
func (s *Store) ChainJobs(ctx context.Context, chainIDs []uuid.UUID) ([]Job, error) {
	return s.queryJobs(ctx, "SELECT "+listJobColumns+" FROM jobs WHERE chain_id = ANY($1) ORDER BY scheduled_at, id", chainIDs)
}

// ProjectChains returns a project's chains, newest first, limited to limit.
func (s *Store) ProjectChains(ctx context.Context, projectID int64, includeDeleted bool, limit int) ([]Chain, error) {
	q := "SELECT " + chainColumns + " FROM chains WHERE project_id = $1"
	if !includeDeleted {
		q += " AND status <> 'deleted'"
	}
	rows, err := s.pool.Query(ctx, q+" ORDER BY started_at DESC LIMIT $2", projectID, limit)
	if err != nil {
		return nil, dbError(err, "list chains")
	}
	defer rows.Close()
	chains := []Chain{}
	for rows.Next() {
		c, err := scanChain(rows)
		if err != nil {
			return nil, dbError(err, "scan chain")
		}
		chains = append(chains, *c)
	}
	return chains, dbError(rows.Err(), "list chains")
}

// JobStats counts jobs by status and sums the size of successful backups.
type JobStats struct {
	Success int   `json:"success"`
	Warning int   `json:"warning"`
	Failed  int   `json:"failed"`
	Skipped int   `json:"skipped"`
	Bytes   int64 `json:"bytes"`
}

// Stats summarizes the jobs that finished in [from, to) (PRD D-2).
func (s *Store) Stats(ctx context.Context, from, to time.Time) (*JobStats, error) {
	var st JobStats
	err := s.pool.QueryRow(ctx, `SELECT
			count(*) FILTER (WHERE status = 'success'),
			count(*) FILTER (WHERE status = 'warning'),
			count(*) FILTER (WHERE status IN ('failed', 'canceled')),
			count(*) FILTER (WHERE status = 'skipped'),
			coalesce(sum(compressed_size) FILTER (WHERE status IN ('success', 'warning')), 0)
		FROM jobs WHERE finished_at >= $1 AND finished_at < $2`, from, to).
		Scan(&st.Success, &st.Warning, &st.Failed, &st.Skipped, &st.Bytes)
	return &st, dbError(err, "job stats")
}

// JobCount counts the jobs of one project, type and status.
type JobCount struct {
	HostID    int64
	ProjectID int64
	Project   string
	Type      api.JobType
	Status    api.JobStatus
	Count     int
	// Bytes is the total compressed size.
	Bytes int64
	// AvgDuration is the mean run time of the jobs that finished.
	AvgDuration time.Duration
}

// JobCounts groups the jobs matching f (its page is ignored) by host,
// project, type and status.
func (s *Store) JobCounts(ctx context.Context, f JobFilter) ([]JobCount, error) {
	w := f.where()
	rows, err := s.pool.Query(ctx, `SELECT host_id, coalesce(project_id, 0), project, type, status, count(*),
			coalesce(sum(compressed_size), 0)::bigint,
			coalesce(avg(extract(epoch FROM finished_at - started_at)) FILTER (WHERE finished_at IS NOT NULL AND started_at IS NOT NULL), 0)
		FROM jobs`+w.String()+" GROUP BY 1, 2, 3, 4, 5 ORDER BY 3, 1, 4, 5", w.args...)
	if err != nil {
		return nil, dbError(err, "count jobs")
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (JobCount, error) {
		var (
			c   JobCount
			avg float64
		)
		err := row.Scan(&c.HostID, &c.ProjectID, &c.Project, &c.Type, &c.Status, &c.Count, &c.Bytes, &avg)
		c.AvgDuration = time.Duration(avg * float64(time.Second))
		return c, err
	})
	return out, dbError(err, "count jobs")
}

// LastSuccess is the newest successful backup of a project (PRD D-3).
type LastSuccess struct {
	ProjectID int64
	Type      api.JobType
	At        time.Time
}

// LastSuccesses returns, for every project and job type, when the newest
// successful backup finished.
func (s *Store) LastSuccesses(ctx context.Context) ([]LastSuccess, error) {
	rows, err := s.pool.Query(ctx, `SELECT project_id, type, max(finished_at) FROM jobs
		WHERE project_id IS NOT NULL AND status IN ('success', 'warning') GROUP BY project_id, type`)
	if err != nil {
		return nil, dbError(err, "last successes")
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (LastSuccess, error) {
		var l LastSuccess
		err := row.Scan(&l.ProjectID, &l.Type, &l.At)
		l.At = l.At.UTC()
		return l, err
	})
	return out, dbError(err, "last successes")
}

// UnalertedFailures returns up to limit failed jobs not yet pushed as alerts
// (PRD W-5), oldest planned first.
func (s *Store) UnalertedFailures(ctx context.Context, limit int) ([]Job, error) {
	return s.queryJobs(ctx, "SELECT "+listJobColumns+` FROM jobs WHERE status = 'failed' AND alerted_at IS NULL
		ORDER BY scheduled_at, id LIMIT $1`, limit)
}

// MarkAlerted records that the failures of jobs were pushed; nil marks all
// failed jobs, so that only later failures are alerted.
func (s *Store) MarkAlerted(ctx context.Context, ids []uuid.UUID, at time.Time) error {
	var err error
	if ids == nil {
		_, err = s.pool.Exec(ctx, "UPDATE jobs SET alerted_at = $1 WHERE status = 'failed' AND alerted_at IS NULL", at)
	} else {
		_, err = s.pool.Exec(ctx, "UPDATE jobs SET alerted_at = $1 WHERE id = ANY($2) AND alerted_at IS NULL", at, ids)
	}
	return dbError(err, "mark alerted jobs")
}
