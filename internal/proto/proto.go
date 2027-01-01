// Package proto holds the types shared by the homebase client and the shipd
// agent on the server, and homebase's error codes. The agent always writes
// exactly one JSON Response to stdout; progress goes to stderr.
package proto

import (
	"encoding/json"
	"fmt"
	"time"
)

// Error codes are stable: agents may branch on them.
const (
	CodeUsage          = "usage"
	CodeConfig         = "config"
	CodeStackUnknown   = "stack_not_detected"
	CodeDepsMissing    = "dependencies_missing"
	CodeConfirm        = "confirmation_required"
	CodeServerNotReady = "server_not_ready"
	CodeOutdated       = "homebase_outdated" // the server has a newer shipd

	// the dev server on this Mac
	CodePortInUse      = "port_in_use"
	CodeStartFailed    = "start_failed"  // the process exited while starting
	CodeNotListening   = "not_listening" // running, but the port never opened
	CodeLaunchd        = "launchd_failed"
	CodeServerNotFound = "server_not_found" // no dev server for this folder

	// deploys
	CodeEnvMissing = "env_missing" // not all of required_env is set on the server
	CodeBuild      = "build_failed"
	CodeUpload     = "upload_failed"
	CodeContainer  = "container_failed"
	CodeHealth     = "health_check_failed"
	CodeProxy      = "proxy_config_failed"
	CodeRelease    = "release_command_failed"
	CodeDatabase   = "database_failed"
	CodeLocked     = "deploy_in_progress"
	CodeSSH        = "ssh_failed"
	CodeNotFound   = "app_not_found" // not deployed on the server
	CodeNoPrevious = "no_previous_release"
	CodeNoRelease  = "release_not_found" // not one of those that are kept
	CodeJob        = "job_failed"
	CodeBackup     = "backup_failed"
	CodeRun        = "run_failed" // the program of `homebase run`, whose exit code it has

	CodeInternal = "internal"
)

// What visitors of a site with `password = true` log in with: this user name and
// the value of this variable in the app's env.
const (
	PasswordUser = "guest"
	PasswordEnv  = "SITE_PASSWORD"
)

type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
	Logs    string `json:"logs,omitempty"`
	// ExitCode is that of the program of `homebase run`; homebase ends with it, too.
	ExitCode int `json:"exit_code,omitempty"`
}

func (e *Error) Error() string { return e.Message }

func Errf(code, hint, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...), Hint: hint}
}

// ExitCode maps error codes to process exit codes.
func ExitCode(code string) int {
	switch code {
	case CodeUsage, CodeConfirm:
		return 2
	case CodeConfig, CodeStackUnknown, CodeDepsMissing, CodeServerNotReady, CodeOutdated, CodeEnvMissing:
		return 3
	case CodeBuild, CodeUpload:
		return 4
	case CodePortInUse, CodeStartFailed, CodeNotListening, CodeLaunchd,
		CodeContainer, CodeHealth, CodeProxy, CodeLocked, CodeRelease, CodeDatabase, CodeJob, CodeBackup, CodeRun:
		return 5
	case CodeSSH:
		return 6
	case CodeServerNotFound, CodeNotFound, CodeNoPrevious, CodeNoRelease:
		return 7
	}
	return 1
}

type Response struct {
	OK    bool            `json:"ok"`
	Data  json.RawMessage `json:"data,omitempty"`
	Error *Error          `json:"error,omitempty"`
}

type Release struct {
	ID            string    `json:"id"`
	Image         string    `json:"image"`
	Container     string    `json:"container"`
	HostPort      int       `json:"host_port"`
	ContainerPort int       `json:"container_port"`
	DeployedAt    time.Time `json:"deployed_at"`
	Kind          string    `json:"kind,omitempty"`        // empty: from before this was recorded
	By            string    `json:"by,omitempty"`          // who, and on which machine
	RollbackOf    string    `json:"rollback_of,omitempty"` // the release whose version runs again
	*Source
}

// How a release came about.
const (
	ReleaseDeploy   = "deploy"
	ReleaseRollback = "rollback"
	ReleaseRestart  = "restart" // the same version again, e.g. with other env vars
)

// Source is the git commit a version was built from. A restart or rollback has
// that of its version.
type Source struct {
	Commit  string `json:"commit"`
	Subject string `json:"subject,omitempty"`
	Dirty   bool   `json:"dirty,omitempty"` // there were uncommitted changes, too
}

// ReleaseInfo is a line of `homebase releases`.
type ReleaseInfo struct {
	Release
	Current     bool `json:"current"`
	CanRollBack bool `json:"can_roll_back"`
	HasLog      bool `json:"has_log"`
}

type ReleaseList struct {
	App      string        `json:"app"`
	Releases []ReleaseInfo `json:"releases"` // newest first
}

type App struct {
	Name    string   `json:"name"`
	Domain  string   `json:"domain"`
	Aliases []string `json:"aliases,omitempty"` // more domains served by the same container
	// Redirects are those of the Aliases that lead visitors to Domain instead
	// of serving the app.
	Redirects []string `json:"redirects,omitempty"`
	// Paths are the only ones the app answers on its domains ("/pair", "/v1/*");
	// other apps can have the rest. Empty: all that no other app claims.
	Paths []string `json:"paths,omitempty"`
	URL   string   `json:"url"`
	TLS   bool     `json:"tls"`
	// HealthPath is the path that must answer HTTP, or "tcp:PORT" or "tls:PORT".
	HealthPath string `json:"health_path"`
	// Ports are public ones that go straight to the container, without the
	// proxy ("8443/tcp", "3478/udp").
	Ports []string `json:"ports,omitempty"`
	// StopFirst: two releases must not run at once, see StopsFirst.
	StopFirst bool     `json:"stop_first,omitempty"`
	Volumes   []string `json:"volumes,omitempty"` // container paths backed by persistent volumes
	Memory    string   `json:"memory,omitempty"`  // docker memory limit, e.g. "256m"; empty = none
	// VolumePrefix is the name the app's volumes were created under, set when
	// the app was renamed: docker volumes cannot be renamed, so they keep it.
	VolumePrefix string `json:"volume_prefix,omitempty"`
	// Private apps have no domain and no proxy route. Other apps on the server
	// reach them at http://<name>:<port>; Aliases are then more such names.
	Private bool `json:"private,omitempty"`
	// PasswordHash is the bcrypt hash of the password that the proxy asks
	// visitors for, in place of the value of PasswordEnv. Empty: an open site.
	PasswordHash string `json:"password_hash,omitempty"`
	// Seeded is set when files were pushed to the volumes before the first
	// release: docker then no longer gives them the owner the image wants.
	Seeded bool `json:"seeded,omitempty"`
	// BackupPaths are the container paths the nightly backup saves. null: not
	// decided, which status points out when there are volumes; []: none.
	BackupPaths []string `json:"backup_paths"`
	Jobs        []Job    `json:"jobs,omitempty"`
	Current     *Release `json:"current,omitempty"`
	Previous    *Release `json:"previous,omitempty"` // the last one of another version
	// History are the releases before Current, newest first; only the last few.
	History    []*Release `json:"history,omitempty"`
	CertByShip bool       `json:"cert_by_ship,omitempty"`
	UpdatedAt  time.Time  `json:"updated_at"`
}

// StopsFirst tells whether the current release stops before the next one
// starts, since only one can have the ports or the files.
func (a *App) StopsFirst() bool { return a.StopFirst || len(a.Ports) > 0 }

// Job is a command that runs on a schedule in its own container, with the
// current release's image and the app's env and volumes. It is also the
// [[deploy.jobs]] table of homebase.toml.
type Job struct {
	Name     string `json:"name" toml:"name"`
	Schedule string `json:"schedule" toml:"schedule"`                     // cron: minute hour day month weekday
	Timezone string `json:"timezone,omitempty" toml:"timezone,omitempty"` // default UTC
	Command  string `json:"command" toml:"command"`
	Memory   string `json:"memory,omitempty" toml:"memory,omitempty"`   // limit like "4g"; not the app's
	Timeout  string `json:"timeout,omitempty" toml:"timeout,omitempty"` // like "4h"; default 24h
}

// States of a job's run.
const (
	RunRunning     = "running"
	RunOK          = "ok"
	RunFailed      = "failed"
	RunTimeout     = "timeout"
	RunOOM         = "out_of_memory"
	RunStopped     = "stopped"     // by `homebase job stop`, or the server shut down
	RunInterrupted = "interrupted" // ended without a result, e.g. the server lost power
)

// RunStart is a one-off command that is ready to run, RunResult how it ended:
// ok, failed, out_of_memory, stopped (the connection ended) or interrupted (it
// did not start, or is gone).
type RunStart struct {
	App       string `json:"app"`
	Release   string `json:"release"`
	Container string `json:"container"`
}

type RunResult struct {
	State    string `json:"state"`
	ExitCode int    `json:"exit_code"`
}

// JobRun is one run of a job.
type JobRun struct {
	ID       string     `json:"id"`
	State    string     `json:"state"`
	Trigger  string     `json:"trigger"` // schedule | manual
	Started  time.Time  `json:"started"`
	Finished *time.Time `json:"finished,omitempty"`
	ExitCode int        `json:"exit_code"`
	Release  string     `json:"release,omitempty"`
	Error    string     `json:"error,omitempty"`
}

type JobStatus struct {
	Job
	Running bool       `json:"running"`
	Next    *time.Time `json:"next,omitempty"`
	Last    *JobRun    `json:"last,omitempty"`
	Runs    []JobRun   `json:"runs,omitempty"` // newest first; only in `homebase job`
}

// VolumeFile is a file in an app's volume. Path is the container path.
type VolumeFile struct {
	Path  string    `json:"path"`
	Size  int64     `json:"size"`
	Mtime time.Time `json:"mtime"`
	Dir   bool      `json:"dir,omitempty"`
}

// PushFile is a file to upload; Rel is relative to the destination, "" when
// the destination is the file itself.
type PushFile struct {
	Rel   string    `json:"rel"`
	Size  int64     `json:"size"`
	Mtime time.Time `json:"mtime"`
	Mode  uint32    `json:"mode"`
	// filled in by the server
	ID     string `json:"id,omitempty"`
	Offset int64  `json:"offset,omitempty"` // bytes that are already there
	State  string `json:"state,omitempty"`  // "" = send it | uploaded | same (already in place)
}

// PushPlan is what `shipd volume begin` returns.
type PushPlan struct {
	Dest  string     `json:"dest"` // container path the files go to
	Files []PushFile `json:"files"`
}

// PullFile asks for a file of a volume from an offset.
type PullFile struct {
	Path   string `json:"path"`
	ID     string `json:"id"`
	Offset int64  `json:"offset"`
	Size   int64  `json:"size"`
}

// Database is an app's database in the server's shared Postgres.
type Database struct {
	Engine    string    `json:"engine"`
	Name      string    `json:"name"`
	User      string    `json:"user"`
	Host      string    `json:"host"`
	CreatedAt time.Time `json:"created_at"`
}

type Backup struct {
	App       string    `json:"app"`
	Path      string    `json:"path"`
	Size      int64     `json:"size"`
	CreatedAt time.Time `json:"created_at"`
}

// BackupStatus tells how an app's backups are doing.
type BackupStatus struct {
	Last     *time.Time `json:"last,omitempty"` // the last good one
	Bytes    int64      `json:"bytes,omitempty"`
	Error    string     `json:"error,omitempty"`     // why the newest attempt failed
	Copied   *time.Time `json:"copied,omitempty"`    // the newest backup that is also on another machine
	CopiedTo string     `json:"copied_to,omitempty"` // that machine
	// the newest backup that is on a third machine, and which that is
	Offsite   *time.Time `json:"offsite,omitempty"`
	OffsiteOn string     `json:"offsite_on,omitempty"`
	Tested    *time.Time `json:"tested,omitempty"` // the last time one was unpacked and checked
	Warnings  []string   `json:"warnings,omitempty"`
}

// Snapshot is a backup of an app: files, database, env and homebase's record.
type Snapshot struct {
	ID       string    `json:"id"`
	App      string    `json:"app"`
	AppID    string    `json:"app_id"` // the app's first name; a rename keeps it
	Kind     string    `json:"kind"`   // nightly | manual | safety (taken before a restore)
	Time     time.Time `json:"time"`
	Bytes    int64     `json:"bytes"`
	OnServer bool      `json:"on_server"`
	OnMac    bool      `json:"on_this_machine"`
}

// Key identifies a backup on the server and in the Mac's copies: its ID differs
// between them.
func (s *Snapshot) Key() string { return s.AppID + " " + s.Time.UTC().Format(time.RFC3339Nano) }

// BackupInfo is what a machine needs to copy the server's backups.
type BackupInfo struct {
	Repo string `json:"repo"`
	Key  string `json:"key"`
}

// BackupCopied reports which backups a machine has.
type BackupCopied struct {
	Machine string               `json:"machine"`
	At      time.Time            `json:"at"`
	Newest  map[string]time.Time `json:"newest"`            // by app ID
	Offsite bool                 `json:"offsite,omitempty"` // a third copy, made from another machine's
}

// BackupCheck is the result of unpacking a backup and looking at its files.
type BackupCheck struct {
	App      string   `json:"app"`
	Snapshot string   `json:"snapshot"`
	Files    int      `json:"files"`
	Bytes    int64    `json:"bytes"`
	SQLite   []string `json:"sqlite,omitempty"` // databases that passed integrity_check
	Tables   int      `json:"postgres_tables,omitempty"`
}

// Resources is a point-in-time snapshot of what an app uses.
type Resources struct {
	CPUPercent    float64 `json:"cpu_percent"`               // 100 = one full core
	MemBytes      int64   `json:"mem_bytes"`                 // memory held, without file cache
	MemLimitBytes int64   `json:"mem_limit_bytes,omitempty"` // set when the app has a memory limit
	VolumeBytes   int64   `json:"volume_bytes,omitempty"`
	DatabaseBytes int64   `json:"database_bytes,omitempty"`
}

// SharedApp is another app on one of an app's domains.
type SharedApp struct {
	App    string   `json:"app"`
	Domain string   `json:"domain"`
	Paths  []string `json:"paths,omitempty"` // empty: the ones no app claims
}

type AppStatus struct {
	App                      // without PasswordHash
	Password   bool          `json:"password,omitempty"`    // visitors are asked for one
	SharedWith []SharedApp   `json:"shared_with,omitempty"` // the other apps on its domains
	Jobs       []JobStatus   `json:"jobs,omitempty"`        // instead of App's
	Database   *Database     `json:"database,omitempty"`
	Resources  *Resources    `json:"resources,omitempty"`
	Backup     *BackupStatus `json:"backup,omitempty"`
	OOMKills   int           `json:"oom_kills,omitempty"` // out-of-memory kills since the current release started
	State      string        `json:"state"`               // running | exited | restarting | stopped (no release, e.g. destroyed with data kept)
	Healthy    bool          `json:"healthy"`
	Restarts   int           `json:"restarts"`
}

// Where a check can be made from.
const (
	FromAnywhere = "anywhere"
	FromServer   = "server" // the target is an address on the server itself
)

// Checks is what a monitoring system should watch on a server (`shipd checks`).
// Other programs read it: fields may be added, but not renamed or removed.
type Checks struct {
	Checks []Check `json:"checks"`
	Timers []Timer `json:"timers"`
}

// Check is an address at which an app must answer.
type Check struct {
	App       string `json:"app"`
	Container string `json:"container"`       // of the current release; every deploy changes it
	Type      string `json:"type"`            // http | tcp | tls
	Target    string `json:"target"`          // URL, or host:port
	From      string `json:"from"`            // anywhere | server
	Alias     bool   `json:"alias,omitempty"` // the target is on one of the app's aliases, not its main domain
	// OKBelow: any HTTP status below it is fine, without following redirects.
	OKBelow int `json:"ok_below,omitempty"`
	// AnyCertificate: the app brings its own, which may be self-signed.
	AnyCertificate bool `json:"any_certificate,omitempty"`
}

// Timer is a systemd timer that must be active. Its service fails if a run does.
type Timer struct {
	Kind    string `json:"kind"` // job | backup | database_backup
	App     string `json:"app,omitempty"`
	Job     string `json:"job,omitempty"`
	Timer   string `json:"timer"`
	Service string `json:"service"`
}

type DeployResult struct {
	App        string      `json:"app"`
	Private    bool        `json:"private,omitempty"`
	Jobs       []JobStatus `json:"jobs,omitempty"`
	URL        string      `json:"url"`
	Domain     string      `json:"domain"`
	Aliases    []string    `json:"aliases,omitempty"`
	Redirects  []string    `json:"redirects,omitempty"` // those of the aliases that lead to the domain
	Paths      []string    `json:"paths,omitempty"`
	Ports      []string    `json:"ports,omitempty"`
	SharedWith []SharedApp `json:"shared_with,omitempty"`
	Password   bool        `json:"password,omitempty"` // visitors are asked for one
	TLS        bool        `json:"tls"`
	Release    Release     `json:"release"`
	Warnings   []string    `json:"warnings,omitempty"`
}

// RenameResult is what `shipd rename` returns.
type RenameResult struct {
	App         string   `json:"app"`
	RenamedFrom string   `json:"renamed_from"`
	Private     bool     `json:"private,omitempty"`
	Domain      string   `json:"domain"`
	Aliases     []string `json:"aliases,omitempty"`
	Redirects   []string `json:"redirects,omitempty"`
	URL         string   `json:"url,omitempty"`
	TLS         bool     `json:"tls"`
	Volumes     []string `json:"volumes,omitempty"`  // docker volumes, which keep their names
	Database    string   `json:"database,omitempty"` // the Postgres database, which keeps its name
	Warnings    []string `json:"warnings,omitempty"`
}

type ServerInfo struct {
	Arch         string     `json:"arch"`
	PublicIP     string     `json:"public_ip"`
	BaseDomain   string     `json:"base_domain,omitempty"`
	WildcardDNS  string     `json:"wildcard_dns,omitempty"` // set when *.base_domain has one shared certificate
	Proxy        string     `json:"proxy"`                  // caddy | nginx
	ProxyVersion string     `json:"proxy_version"`
	NginxDir     string     `json:"nginx_dir,omitempty"`
	SSLListen    []string   `json:"ssl_listen,omitempty"`
	Docker       string     `json:"docker"`
	Apps         int        `json:"apps"`
	CPUs         int        `json:"cpus"`
	Load1        float64    `json:"load1"`
	MemTotal     int64      `json:"mem_total_bytes"`
	MemAvailable int64      `json:"mem_available_bytes"`
	Postgres     *Resources `json:"postgres,omitempty"` // shared Postgres container's usage
	DiskTotal    int64      `json:"disk_total_bytes"`
	DiskFree     int64      `json:"disk_free_bytes"`
}
