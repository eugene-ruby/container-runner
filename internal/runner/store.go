package runner

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"modernc.org/sqlite"
	_ "modernc.org/sqlite"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

type Store struct {
	DB       *sql.DB
	Instance string
}

const schema = `
CREATE TABLE IF NOT EXISTS schema_migrations(version INTEGER PRIMARY KEY);
CREATE TABLE IF NOT EXISTS metadata(key TEXT PRIMARY KEY,value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS jobs(
 id INTEGER PRIMARY KEY, public_id TEXT NOT NULL UNIQUE,
 status TEXT NOT NULL CHECK(status IN ('creating','active','deleting','deleted')),
 created_at TEXT NOT NULL,updated_at TEXT NOT NULL,deleted_at TEXT,
 network_name TEXT NOT NULL UNIQUE,network_id TEXT NOT NULL DEFAULT '',network_observation TEXT NOT NULL DEFAULT 'unknown');
CREATE TABLE IF NOT EXISTS volumes(
 id INTEGER PRIMARY KEY,job_id INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
 name TEXT NOT NULL,physical_name TEXT NOT NULL UNIQUE,docker_id TEXT NOT NULL DEFAULT '',
 observation TEXT NOT NULL DEFAULT 'unknown',deleted_at TEXT,UNIQUE(job_id,name));
CREATE TABLE IF NOT EXISTS containers(
 id INTEGER PRIMARY KEY,job_id INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
 name TEXT NOT NULL,physical_name TEXT NOT NULL UNIQUE,docker_id TEXT NOT NULL DEFAULT '',image TEXT NOT NULL,
 mounts TEXT NOT NULL,ports TEXT NOT NULL,observation TEXT NOT NULL DEFAULT 'unknown',
 created_at TEXT NOT NULL,updated_at TEXT NOT NULL,deleted_at TEXT,UNIQUE(job_id,name));
CREATE TABLE IF NOT EXISTS port_allocations(
 host_port INTEGER PRIMARY KEY CHECK(host_port BETWEEN 1 AND 65535),
 container_id INTEGER NOT NULL REFERENCES containers(id) ON DELETE CASCADE,
 container_port INTEGER NOT NULL CHECK(container_port BETWEEN 1 AND 65535));
CREATE TABLE IF NOT EXISTS findings(job_public_id TEXT NOT NULL,kind TEXT NOT NULL,physical_name TEXT NOT NULL,reason TEXT NOT NULL,
 PRIMARY KEY(job_public_id,kind,physical_name));
CREATE INDEX IF NOT EXISTS jobs_retention ON jobs(deleted_at) WHERE status='deleted';
INSERT OR IGNORE INTO schema_migrations(version) VALUES(1);
`

func OpenStore(filename string) (*Store, error) {
	if e := os.MkdirAll(filepath.Dir(filename), 0700); e != nil {
		return nil, e
	}
	// Create with restricted permissions before SQLite opens it (including on first boot).
	f, e := os.OpenFile(filename, os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return nil, e
	}
	f.Close()
	u := url.URL{Scheme: "file", Path: filename}
	q := u.Query()
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(FULL)")
	u.RawQuery = q.Encode()
	db, e := sql.Open("sqlite", u.String())
	if e != nil {
		return nil, e
	}
	db.SetMaxOpenConns(1)
	s := &Store{DB: db}
	if e = s.migrate(); e != nil {
		db.Close()
		return nil, e
	}
	return s, nil
}
func (s *Store) migrate() error {
	tx, e := s.DB.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if _, e = tx.Exec(schema); e != nil {
		return e
	}
	if _, e = tx.Exec("INSERT OR IGNORE INTO metadata(key,value) VALUES('instance_id',?)", uuid.NewString()); e != nil {
		return e
	}
	if e = tx.QueryRow("SELECT value FROM metadata WHERE key='instance_id'").Scan(&s.Instance); e != nil {
		return e
	}
	return tx.Commit()
}
func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }
func dbError(e error) error {
	var se *sqlite.Error
	if errors.As(e, &se) && se.Code()&255 == 19 {
		return conflict()
	}
	return e
}
func (s *Store) createJob(ctx context.Context, in JobInput) error {
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	t := now()
	r, e := tx.ExecContext(ctx, "INSERT INTO jobs(public_id,status,created_at,updated_at,network_name) VALUES(?,'creating',?,?,?)", in.PublicID, t, t, physical())
	if e != nil {
		return dbError(e)
	}
	id, e := r.LastInsertId()
	if e != nil {
		return e
	}
	for _, v := range in.Volumes {
		if _, e = tx.ExecContext(ctx, "INSERT INTO volumes(job_id,name,physical_name) VALUES(?,?,?)", id, v.Name, physical()); e != nil {
			return dbError(e)
		}
	}
	return tx.Commit()
}
func (s *Store) job(ctx context.Context, id string) (Job, error) {
	j := Job{Volumes: []Volume{}, Containers: []Container{}, Discrepancies: []Finding{}}
	j.Network.Kind = "network"
	j.Network.Name = "network"
	e := s.DB.QueryRowContext(ctx, "SELECT id,public_id,status,created_at,updated_at,deleted_at,network_name,network_id,network_observation FROM jobs WHERE public_id=?", id).Scan(&j.ID, &j.PublicID, &j.Status, &j.CreatedAt, &j.UpdatedAt, &j.DeletedAt, &j.Network.PhysicalName, &j.Network.DockerID, &j.Network.Observation)
	if errors.Is(e, sql.ErrNoRows) {
		return j, fail(404, "not_found", "Job not found.")
	}
	if e != nil {
		return j, e
	}
	rows, e := s.DB.QueryContext(ctx, "SELECT id,name,physical_name,docker_id,observation,deleted_at FROM volumes WHERE job_id=? ORDER BY id", j.ID)
	if e != nil {
		return j, e
	}
	for rows.Next() {
		v := Volume{}
		v.Kind = "volume"
		if e = rows.Scan(&v.ID, &v.Name, &v.PhysicalName, &v.DockerID, &v.Observation, &v.DeletedAt); e != nil {
			rows.Close()
			return j, e
		}
		j.Volumes = append(j.Volumes, v)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return j, e
	}
	rows, e = s.DB.QueryContext(ctx, "SELECT id,name,physical_name,docker_id,image,mounts,ports,observation,created_at,updated_at,deleted_at FROM containers WHERE job_id=? ORDER BY id", j.ID)
	if e != nil {
		return j, e
	}
	for rows.Next() {
		c := Container{}
		c.Kind = "container"
		var m, p string
		if e = rows.Scan(&c.ID, &c.Name, &c.PhysicalName, &c.DockerID, &c.Image, &m, &p, &c.Observation, &c.CreatedAt, &c.UpdatedAt, &c.DeletedAt); e != nil {
			rows.Close()
			return j, e
		}
		if e = json.Unmarshal([]byte(m), &c.Volumes); e != nil {
			rows.Close()
			return j, e
		}
		if e = json.Unmarshal([]byte(p), &c.Ports); e != nil {
			rows.Close()
			return j, e
		}
		j.Containers = append(j.Containers, c)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return j, e
	}
	if j.Status == "deleted" {
		j.Network.DeletedAt = j.DeletedAt
	}
	j.Discrepancies, e = s.findings(ctx, id)
	return j, e
}
func (s *Store) createContainer(ctx context.Context, j Job, in ContainerInput) error {
	mounts, ports := in.Volumes, in.Ports
	if mounts == nil {
		mounts = []MountInput{}
	}
	if ports == nil {
		ports = []PortInput{}
	}
	m, _ := json.Marshal(mounts)
	p, _ := json.Marshal(ports)
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	t := now()
	r, e := tx.ExecContext(ctx, "INSERT INTO containers(job_id,name,physical_name,image,mounts,ports,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)", j.ID, in.Name, physical(), in.Image, string(m), string(p), t, t)
	if e != nil {
		return dbError(e)
	}
	cid, e := r.LastInsertId()
	if e != nil {
		return e
	}
	for _, port := range in.Ports {
		if _, e = tx.ExecContext(ctx, "INSERT INTO port_allocations(host_port,container_id,container_port) VALUES(?,?,?)", port.HostPort, cid, port.ContainerPort); e != nil {
			return dbError(e)
		}
	}
	if _, e = tx.ExecContext(ctx, "UPDATE jobs SET updated_at=? WHERE id=?", t, j.ID); e != nil {
		return e
	}
	return tx.Commit()
}
func (s *Store) record(ctx context.Context, j Job, r Resource, id, observation string) error {
	var e error
	switch r.Kind {
	case "network":
		_, e = s.DB.ExecContext(ctx, "UPDATE jobs SET network_id=?,network_observation=? WHERE id=?", id, observation, j.ID)
	case "volume", "container":
		table := r.Kind + "s"
		_, e = s.DB.ExecContext(ctx, fmt.Sprintf("UPDATE %s SET docker_id=?,observation=? WHERE job_id=? AND name=?", table), id, observation, j.ID, r.Name)
	default:
		return fmt.Errorf("invalid resource kind")
	}
	return e
}
func (s *Store) status(ctx context.Context, j Job, status string) error {
	var deleted *string
	if status == "deleted" {
		v := now()
		deleted = &v
	}
	_, e := s.DB.ExecContext(ctx, "UPDATE jobs SET status=?,updated_at=?,deleted_at=COALESCE(deleted_at,?) WHERE id=?", status, now(), deleted, j.ID)
	return e
}
func (s *Store) deleteContainer(ctx context.Context, c Container) error {
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if _, e = tx.ExecContext(ctx, "DELETE FROM port_allocations WHERE container_id=?", c.ID); e != nil {
		return e
	}
	if _, e = tx.ExecContext(ctx, "UPDATE containers SET deleted_at=COALESCE(deleted_at,?),updated_at=?,observation='deleted' WHERE id=?", now(), now(), c.ID); e != nil {
		return e
	}
	return tx.Commit()
}
func (s *Store) ids(ctx context.Context, status string, limit, offset int) ([]string, error) {
	q := "SELECT public_id FROM jobs"
	args := []any{}
	if status != "" {
		q += " WHERE status=?"
		args = append(args, status)
	}
	q += " ORDER BY id DESC LIMIT ? OFFSET ?"
	args = append(args, limit, offset)
	rows, e := s.DB.QueryContext(ctx, q, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			return nil, e
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
func (s *Store) findings(ctx context.Context, id string) ([]Finding, error) {
	q := "SELECT job_public_id,kind,physical_name,reason FROM findings"
	args := []any{}
	if id != "" {
		q += " WHERE job_public_id=?"
		args = append(args, id)
	}
	q += " ORDER BY job_public_id,kind,physical_name"
	rows, e := s.DB.QueryContext(ctx, q, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Finding{}
	for rows.Next() {
		var f Finding
		if e = rows.Scan(&f.JobID, &f.Kind, &f.PhysicalName, &f.Reason); e != nil {
			return nil, e
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// Called under the Job mutex after fresh Docker absence checks. Recheck the
// exact original deletion timestamp as well as status and retention cutoff.
func (s *Store) purgeJob(ctx context.Context, j Job, cutoff string) error {
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	result, e := tx.ExecContext(ctx, "DELETE FROM jobs WHERE id=? AND status='deleted' AND deleted_at=? AND deleted_at<?", j.ID, j.DeletedAt, cutoff)
	if e != nil {
		return e
	}
	count, e := result.RowsAffected()
	if e != nil {
		return e
	}
	if count == 1 {
		if _, e = tx.ExecContext(ctx, "DELETE FROM findings WHERE job_public_id=?", j.PublicID); e != nil {
			return e
		}
	}
	return tx.Commit()
}
