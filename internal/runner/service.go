package runner

import (
	"context"
	"errors"
	"fmt"
	"time"
)

type Service struct {
	Store  *Store
	Engine Engine
	locks  keyedLocks
}

func NewService(s *Store, e Engine) *Service { return &Service{Store: s, Engine: e} }
func (s *Service) labels(j Job, r Resource) map[string]string {
	return map[string]string{labelPrefix + "instance": s.Store.Instance, labelPrefix + "job": j.PublicID, labelPrefix + "kind": r.Kind, labelPrefix + "name": r.Name}
}
func (s *Service) inspect(ctx context.Context, j Job, r Resource) (Observed, error) {
	o, e := s.Engine.Inspect(ctx, r.Kind, r.PhysicalName)
	if e != nil {
		return o, e
	}
	for k, v := range s.labels(j, r) {
		if o.Labels[k] != v {
			return o, ErrOwnership
		}
	}
	if r.DockerID != "" && r.DockerID != o.ID {
		return o, ErrOwnership
	}
	return o, nil
}
func (s *Service) observe(ctx context.Context, j Job, r *Resource) error {
	o, e := s.inspect(ctx, j, *r)
	r.Runtime = nil
	switch {
	case e == nil:
		r.DockerID = o.ID
		r.Runtime = o.Runtime
		r.Observation = "present"
		if r.DeletedAt != nil {
			r.Observation = "unexpected_present"
		}
	case errors.Is(e, ErrMissing):
		r.Observation = "missing"
		if r.DeletedAt != nil {
			r.Observation = "deleted"
		}
	case errors.Is(e, ErrOwnership):
		r.Observation = "ownership_mismatch"
	default:
		r.Observation = "unavailable"
	}
	return s.Store.record(ctx, j, *r, r.DockerID, r.Observation)
}
func (s *Service) snapshot(ctx context.Context, id string) (Job, error) {
	j, e := s.Store.job(ctx, id)
	if e != nil {
		return j, e
	}
	resources := []*Resource{&j.Network}
	for i := range j.Volumes {
		resources = append(resources, &j.Volumes[i].Resource)
	}
	for i := range j.Containers {
		resources = append(resources, &j.Containers[i].Resource)
	}
	for _, r := range resources {
		if e = s.observe(ctx, j, r); e != nil {
			return j, e
		}
		if r.Observation != "present" && r.Observation != "deleted" {
			j.Discrepancies = append(j.Discrepancies, Finding{j.PublicID, r.Kind, r.PhysicalName, r.Observation})
		}
	}
	return j, nil
}
func (s *Service) Get(ctx context.Context, id string) (Job, error) {
	unlock := s.locks.lock(id)
	defer unlock()
	return s.snapshot(ctx, id)
}
func (s *Service) newResource(ctx context.Context, j Job, r Resource) error {
	// A create must never adopt or mutate a pre-existing resource.
	_, e := s.Engine.Inspect(ctx, r.Kind, r.PhysicalName)
	if !errors.Is(e, ErrMissing) {
		if e != nil {
			return e
		}
		return ErrOwnership
	}
	var dockerID string
	switch r.Kind {
	case "network":
		dockerID, e = s.Engine.CreateNetwork(ctx, r.PhysicalName, s.labels(j, r))
	case "volume":
		dockerID, e = s.Engine.CreateVolume(ctx, r.PhysicalName, s.labels(j, r))
	default:
		return fmt.Errorf("invalid resource kind")
	}
	if e != nil {
		return e
	}
	r.DockerID = dockerID
	if _, e = s.inspect(ctx, j, r); e != nil {
		return e
	}
	return s.Store.record(ctx, j, r, dockerID, "present")
}
func (s *Service) CreateJob(ctx context.Context, in JobInput) (Job, error) {
	id, e := normalizeUUID(in.PublicID)
	if e != nil {
		return Job{}, e
	}
	in.PublicID = id
	if e = in.validate(); e != nil {
		return Job{}, e
	}
	unlock := s.locks.lock(id)
	defer unlock()
	if e = s.Store.createJob(ctx, in); e != nil {
		return Job{}, e
	}
	j, e := s.Store.job(ctx, id)
	if e != nil {
		return j, e
	}
	if e = s.newResource(ctx, j, j.Network); e != nil {
		return j, e
	}
	for _, v := range j.Volumes {
		if e = s.newResource(ctx, j, v.Resource); e != nil {
			return j, e
		}
	}
	if e = s.Store.status(ctx, j, "active"); e != nil {
		return j, e
	}
	return s.snapshot(ctx, id)
}
func containerByName(j Job, name string) (Container, error) {
	for _, c := range j.Containers {
		if c.Name == name {
			return c, nil
		}
	}
	return Container{}, fail(404, "not_found", "Container not found.")
}
func active(j Job) error {
	if j.Status != "active" {
		return fail(409, "job_not_active", "Job must be active for this operation.")
	}
	return nil
}
func (s *Service) CreateContainer(ctx context.Context, id string, in ContainerInput) (Container, error) {
	if e := in.validate(); e != nil {
		return Container{}, e
	}
	unlock := s.locks.lock(id)
	defer unlock()
	j, e := s.Store.job(ctx, id)
	if e != nil {
		return Container{}, e
	}
	if e = active(j); e != nil {
		return Container{}, e
	}
	if _, e = containerByName(j, in.Name); e == nil {
		return Container{}, conflict()
	}
	if _, e = s.inspect(ctx, j, j.Network); e != nil {
		return Container{}, e
	}
	volumes := map[string]string{}
	for _, m := range in.Volumes {
		found := false
		for _, v := range j.Volumes {
			if m.Name == v.Name {
				if _, e = s.inspect(ctx, j, v.Resource); e != nil {
					return Container{}, e
				}
				volumes[v.Name] = v.PhysicalName
				found = true
				break
			}
		}
		if !found {
			return Container{}, invalid("Mount references an unknown Job volume.")
		}
	}
	if e = s.Store.createContainer(ctx, j, in); e != nil {
		return Container{}, e
	}
	j, e = s.Store.job(ctx, id)
	if e != nil {
		return Container{}, e
	}
	c, e := containerByName(j, in.Name)
	if e != nil {
		return c, e
	}
	if _, e = s.Engine.Inspect(ctx, "container", c.PhysicalName); !errors.Is(e, ErrMissing) {
		if e == nil {
			e = ErrOwnership
		}
		return c, e
	}
	dockerID, e := s.Engine.CreateContainer(ctx, c.PhysicalName, in, j.Network.PhysicalName, volumes, s.labels(j, c.Resource))
	if e != nil {
		return c, e
	}
	c.DockerID = dockerID
	if _, e = s.inspect(ctx, j, c.Resource); e != nil {
		return c, e
	}
	if e = s.Store.record(ctx, j, c.Resource, dockerID, "present"); e != nil {
		return c, e
	}
	if e = s.observe(ctx, j, &c.Resource); e != nil {
		return c, e
	}
	return c, nil
}
func (s *Service) GetContainer(ctx context.Context, id, name string) (Container, error) {
	j, e := s.Get(ctx, id)
	if e != nil {
		return Container{}, e
	}
	return containerByName(j, name)
}
func (s *Service) ChangeContainer(ctx context.Context, id, name, action string) (Container, error) {
	unlock := s.locks.lock(id)
	defer unlock()
	j, e := s.Store.job(ctx, id)
	if e != nil {
		return Container{}, e
	}
	if e = active(j); e != nil {
		return Container{}, e
	}
	c, e := containerByName(j, name)
	if e != nil {
		return c, e
	}
	if c.DeletedAt != nil {
		return c, fail(410, "deleted", "Container has been deleted.")
	}
	o, e := s.inspect(ctx, j, c.Resource)
	if e != nil {
		return c, e
	}
	if o.Runtime == nil {
		return c, fmt.Errorf("missing runtime state")
	}
	if action == "start" {
		if !o.Runtime.Running {
			e = s.Engine.Start(ctx, o.ID)
		}
	} else if action == "stop" {
		if o.Runtime.Running {
			e = s.Engine.Stop(ctx, o.ID)
		}
	} else {
		return c, invalid("Invalid action.")
	}
	if e != nil {
		return c, e
	}
	if _, e = s.Store.DB.ExecContext(ctx, "UPDATE containers SET updated_at=? WHERE id=?", now(), c.ID); e != nil {
		return c, e
	}
	if _, e = s.Store.DB.ExecContext(ctx, "UPDATE jobs SET updated_at=? WHERE id=?", now(), j.ID); e != nil {
		return c, e
	}
	if e = s.observe(ctx, j, &c.Resource); e != nil {
		return c, e
	}
	fresh, e := s.Store.job(ctx, id)
	if e != nil {
		return c, e
	}
	updated, e := containerByName(fresh, name)
	updated.Resource = c.Resource
	return updated, e
}
func (s *Service) ContainerLogs(ctx context.Context, id, name string, tail int) (Logs, error) {
	// Inspect under the lock, then read without blocking stop/delete behind logs.
	unlock := s.locks.lock(id)
	j, e := s.Store.job(ctx, id)
	if e != nil {
		unlock()
		return Logs{}, e
	}
	c, e := containerByName(j, name)
	if e != nil {
		unlock()
		return Logs{}, e
	}
	if c.DeletedAt != nil {
		unlock()
		return Logs{}, fail(410, "deleted", "Logs are unavailable after container deletion.")
	}
	o, e := s.inspect(ctx, j, c.Resource)
	unlock()
	if e != nil {
		return Logs{}, e
	}
	return s.Engine.Logs(ctx, o.ID, tail)
}
func (s *Service) removeResource(ctx context.Context, j Job, r Resource) error {
	o, e := s.inspect(ctx, j, r)
	if errors.Is(e, ErrMissing) {
		return nil
	}
	if e != nil {
		return e
	}
	if e = s.Engine.Remove(ctx, r.Kind, o.ID); e != nil {
		return e
	}
	_, e = s.Engine.Inspect(ctx, r.Kind, r.PhysicalName)
	if errors.Is(e, ErrMissing) {
		return nil
	}
	if e == nil {
		return fail(502, "cleanup_incomplete", "Resource is still present after deletion.")
	}
	return e
}
func (s *Service) removeContainer(ctx context.Context, j Job, c Container) error {
	if e := s.removeResource(ctx, j, c.Resource); e != nil {
		return e
	}
	return s.Store.deleteContainer(ctx, c)
}
func (s *Service) DeleteContainer(ctx context.Context, id, name string) error {
	unlock := s.locks.lock(id)
	defer unlock()
	j, e := s.Store.job(ctx, id)
	if e != nil {
		return e
	}
	c, e := containerByName(j, name)
	if e != nil {
		return e
	}
	if e = s.removeContainer(ctx, j, c); e != nil {
		return e
	}
	_, e = s.Store.DB.ExecContext(ctx, "UPDATE jobs SET updated_at=? WHERE id=?", now(), j.ID)
	return e
}
func (s *Service) DeleteJob(ctx context.Context, id string) error {
	unlock := s.locks.lock(id)
	defer unlock()
	j, e := s.Store.job(ctx, id)
	if e != nil {
		return e
	}
	// A completed deletion is audit history, not a new deletion attempt.
	// Keep its status and original timestamp durable even if rechecking or
	// explicit cleanup of a reappeared resource fails or is interrupted.
	if j.Status != "deleted" {
		if e = s.Store.status(ctx, j, "deleting"); e != nil {
			return e
		}
	}
	var failures []error
	for _, c := range j.Containers {
		if e = s.removeContainer(ctx, j, c); e != nil {
			failures = append(failures, e)
		}
	}
	if len(failures) > 0 {
		return errors.Join(failures...)
	}
	for _, v := range j.Volumes {
		if e = s.removeResource(ctx, j, v.Resource); e != nil {
			failures = append(failures, e)
			continue
		}
		if _, e = s.Store.DB.ExecContext(ctx, "UPDATE volumes SET deleted_at=COALESCE(deleted_at,?),observation='deleted' WHERE id=?", now(), v.ID); e != nil {
			failures = append(failures, e)
		}
	}
	if len(failures) > 0 {
		return errors.Join(failures...)
	}
	if e = s.removeResource(ctx, j, j.Network); e != nil {
		return e
	}
	// Detect unexpected instance-labelled resources; do not delete resources which
	// have no corresponding durable registration in this database.
	if e = s.reconcileInventory(ctx); e != nil {
		return e
	}
	fs, e := s.Store.findings(ctx, id)
	if e != nil {
		return e
	}
	if len(fs) > 0 {
		return fail(409, "unregistered_resources", "Unregistered resources require operator inspection.")
	}
	return s.Store.status(ctx, j, "deleted")
}
func (s *Service) reconcileInventory(ctx context.Context) error {
	inventory, e := s.Engine.Inventory(ctx, s.Store.Instance)
	if e != nil {
		return e
	}
	// No Docker calls occur inside this short SQLite transaction.
	tx, e := s.Store.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if _, e = tx.ExecContext(ctx, "DELETE FROM findings"); e != nil {
		return e
	}
	for _, r := range inventory {
		var count int
		switch r.Kind {
		case "network":
			e = tx.QueryRowContext(ctx, "SELECT count(*) FROM jobs WHERE network_name=? AND public_id=?", r.Name, r.Labels[labelPrefix+"job"]).Scan(&count)
		case "volume", "container":
			e = tx.QueryRowContext(ctx, fmt.Sprintf("SELECT count(*) FROM %ss r JOIN jobs j ON j.id=r.job_id WHERE r.physical_name=? AND j.public_id=?", r.Kind), r.Name, r.Labels[labelPrefix+"job"]).Scan(&count)
		default:
			return fmt.Errorf("invalid inventory kind")
		}
		if e != nil {
			return e
		}
		if count == 0 {
			if _, e = tx.ExecContext(ctx, "INSERT OR REPLACE INTO findings(job_public_id,kind,physical_name,reason) VALUES(?,?,?,'unregistered')", r.Labels[labelPrefix+"job"], r.Kind, r.Name); e != nil {
				return e
			}
		}
	}
	return tx.Commit()
}
func (s *Service) Reconcile(ctx context.Context) error {
	if e := s.reconcileInventory(ctx); e != nil {
		return e
	}
	ids, e := s.Store.ids(ctx, "", 2147483647, 0)
	if e != nil {
		return e
	}
	for _, id := range ids {
		if _, e = s.Get(ctx, id); e != nil {
			return e
		}
	}
	return nil
}
func (s *Service) Retain(ctx context.Context, days int) error {
	// Lock order matches every mutation: Job mutex, then SQLite. Recheck the
	// predicate inside DELETE so a concurrent retry cannot lose partial history.
	cutoff := time.Now().UTC().AddDate(0, 0, -days).Format(time.RFC3339Nano)
	rows, e := s.Store.DB.QueryContext(ctx, "SELECT public_id FROM jobs WHERE status='deleted' AND deleted_at<?", cutoff)
	if e != nil {
		return e
	}
	var ids []string
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			rows.Close()
			return e
		}
		ids = append(ids, id)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return e
	}
	for _, id := range ids {
		unlock := s.locks.lock(id)
		e = s.retainJob(ctx, id, cutoff)
		unlock()
		if e != nil {
			return e
		}
	}
	return nil
}

// retainJob requires the Job lock. Docker checks finish before the short
// purge transaction; findings from a prior reconciliation are not proof of
// current absence (or presence).
func (s *Service) retainJob(ctx context.Context, id, cutoff string) error {
	j, e := s.Store.job(ctx, id)
	if e != nil {
		return e
	}
	if j.Status != "deleted" || j.DeletedAt == nil || *j.DeletedAt >= cutoff {
		return nil
	}
	absent, e := s.resourcesAbsent(ctx, j)
	if e != nil {
		return e
	}
	if !absent {
		return nil
	}
	return s.Store.purgeJob(ctx, j, cutoff)
}

// Only a not-found inspection confirms absence. Ownership mismatches and
// dependency failures defer purge. Inventory also catches renamed resources
// and resources which never acquired a matching database registration.
func (s *Service) resourcesAbsent(ctx context.Context, j Job) (bool, error) {
	resources := []Resource{j.Network}
	for _, v := range j.Volumes {
		resources = append(resources, v.Resource)
	}
	for _, c := range j.Containers {
		resources = append(resources, c.Resource)
	}
	for _, r := range resources {
		// Check both durable names and confirmed IDs. An externally renamed
		// container still exists even if its ownership labels were also removed.
		references := []string{r.PhysicalName}
		if r.DockerID != "" && r.DockerID != r.PhysicalName {
			references = append(references, r.DockerID)
		}
		for _, reference := range references {
			candidate := r
			candidate.PhysicalName = reference
			_, e := s.inspect(ctx, j, candidate)
			if e == nil {
				return false, nil
			}
			if !errors.Is(e, ErrMissing) {
				return false, e
			}
		}
	}
	inventory, e := s.Engine.Inventory(ctx, s.Store.Instance)
	if e != nil {
		return false, e
	}
	for _, r := range inventory {
		if r.Labels[labelPrefix+"instance"] == s.Store.Instance && r.Labels[labelPrefix+"job"] == j.PublicID {
			return false, nil
		}
	}
	return true, ctx.Err()
}
