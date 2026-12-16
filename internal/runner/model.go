package runner

import (
	"fmt"
	"github.com/google/uuid"
	"path"
	"regexp"
	"strings"
)

type Fault struct {
	Status        int
	Code, Message string
}

func (e *Fault) Error() string      { return e.Code }
func fail(s int, c, m string) error { return &Fault{s, c, m} }
func invalid(m string) error        { return fail(400, "invalid_request", m) }
func conflict() error {
	return fail(409, "conflict", "The identifier, name, or host port is already reserved.")
}

var ErrMissing = fmt.Errorf("Docker resource missing")
var ErrOwnership = fmt.Errorf("Docker ownership mismatch")

type VolumeInput struct {
	Name string `json:"name"`
}
type JobInput struct {
	PublicID string        `json:"public_id"`
	Volumes  []VolumeInput `json:"volumes"`
}
type MountInput struct {
	Name     string `json:"name"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only"`
}
type PortInput struct {
	ContainerPort int `json:"container_port"`
	HostPort      int `json:"host_port"`
}
type ContainerInput struct {
	Name       string            `json:"name"`
	Image      string            `json:"image"`
	Command    []string          `json:"command"`
	Entrypoint []string          `json:"entrypoint"`
	Env        map[string]string `json:"env"`
	Volumes    []MountInput      `json:"volumes"`
	Ports      []PortInput       `json:"ports"`
}
type Resource struct {
	Kind         string   `json:"kind"`
	Name         string   `json:"name"`
	PhysicalName string   `json:"physical_name"`
	DockerID     string   `json:"docker_id,omitempty"`
	DeletedAt    *string  `json:"deleted_at"`
	Observation  string   `json:"observation"`
	Runtime      *Runtime `json:"runtime,omitempty"`
}
type Runtime struct {
	Status   string `json:"status"`
	Running  bool   `json:"running"`
	ExitCode int    `json:"exit_code"`
}
type Volume struct {
	ID int64 `json:"-"`
	Resource
}
type Container struct {
	ID int64 `json:"-"`
	Resource
	Image     string       `json:"image"`
	Volumes   []MountInput `json:"volumes"`
	Ports     []PortInput  `json:"ports"`
	CreatedAt string       `json:"created_at"`
	UpdatedAt string       `json:"updated_at"`
}
type Job struct {
	ID            int64       `json:"-"`
	PublicID      string      `json:"public_id"`
	Status        string      `json:"status"`
	CreatedAt     string      `json:"created_at"`
	UpdatedAt     string      `json:"updated_at"`
	DeletedAt     *string     `json:"deleted_at"`
	Network       Resource    `json:"network"`
	Volumes       []Volume    `json:"volumes"`
	Containers    []Container `json:"containers"`
	Discrepancies []Finding   `json:"discrepancies"`
}
type Finding struct {
	JobID        string `json:"job_id,omitempty"`
	Kind         string `json:"kind"`
	PhysicalName string `json:"physical_name"`
	Reason       string `json:"reason"`
}

var logicalName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)

func validName(s string) bool { return logicalName.MatchString(s) }
func normalizeUUID(s string) (string, error) {
	u, e := uuid.Parse(s)
	if e != nil || u == uuid.Nil || len(s) != 36 {
		return "", invalid("public_id must be a nonzero UUID.")
	}
	return u.String(), nil
}
func (in JobInput) validate() error {
	if len(in.Volumes) > 128 {
		return invalid("At most 128 volumes are allowed.")
	}
	names := map[string]bool{}
	for _, v := range in.Volumes {
		if !validName(v.Name) || names[v.Name] {
			return invalid("Volume names must be unique and match [a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}.")
		}
		names[v.Name] = true
	}
	return nil
}
func (in ContainerInput) validate() error {
	if !validName(in.Name) || strings.TrimSpace(in.Image) == "" || len(in.Image) > 512 || strings.ContainsAny(in.Image, "\x00\r\n") {
		return invalid("A valid name and image are required.")
	}
	if len(in.Volumes) > 128 || len(in.Ports) > 128 || len(in.Env) > 1024 {
		return invalid("Too many mounts, ports, or environment variables.")
	}
	for k, v := range in.Env {
		if k == "" || strings.ContainsAny(k, "=\x00") || strings.ContainsRune(v, 0) {
			return invalid("Invalid environment variable.")
		}
	}
	for _, args := range [][]string{in.Command, in.Entrypoint} {
		for _, s := range args {
			if strings.ContainsRune(s, 0) {
				return invalid("Invalid command or entrypoint.")
			}
		}
	}
	targets := map[string]bool{}
	for _, v := range in.Volumes {
		if !validName(v.Name) || !path.IsAbs(v.Target) || v.Target == "/" || path.Clean(v.Target) != v.Target || strings.ContainsRune(v.Target, 0) || targets[v.Target] {
			return invalid("Mounts require a managed volume name and a unique, clean absolute target other than /.")
		}
		targets[v.Target] = true
	}
	hp, cp := map[int]bool{}, map[int]bool{}
	for _, p := range in.Ports {
		if p.ContainerPort < 1 || p.ContainerPort > 65535 || p.HostPort < 1 || p.HostPort > 65535 || hp[p.HostPort] || cp[p.ContainerPort] {
			return invalid("Ports must be unique TCP numbers from 1 to 65535.")
		}
		hp[p.HostPort] = true
		cp[p.ContainerPort] = true
	}
	return nil
}
func physical() string { return "cr-" + uuid.NewString() }
