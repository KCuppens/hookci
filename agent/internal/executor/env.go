package executor

import (
	"math"
	"os"
	"slices"
	"strconv"

	"github.com/KCuppens/hookci/agent/internal/store"
)

// EnvInput is everything a job environment is built from.
type EnvInput struct {
	Run         store.Run
	Job         string
	Dir         RunDir
	ProxyEnv    []string // netns.ProxyEnv or Network.Env(); nil without a proxy
	ServiceEnv  []string // Postgres.Env(); nil without services
	InheritPATH bool     // isolation "none": keep the agent's PATH so local toolchains resolve
	CPUs        float64  // cores granted at start; HOOKCI_CPUS is set when positive
	// ChangedFiles is the path to the run's changed-files list, one per
	// line; "" when unknown this run. HOOKCI_CHANGED_FILES is set to it
	// when non-empty.
	ChangedFiles string
}

// BuildJobEnv returns the whole environment of a job, sorted. Backends add
// nothing, so a job never sees the agent's own environment: no env_file
// values, DOCKER_HOST, SSH_AUTH_SOCK, HOOKCI_STATE_DIR or tokens.
func BuildJobEnv(in EnvInput) []string {
	path := JobPATH
	if in.InheritPATH {
		if p := os.Getenv("PATH"); p != "" {
			path = p
		}
	}
	env := []string{
		"PATH=" + path,
		"HOME=" + in.Dir.Home(),
		"TMPDIR=" + in.Dir.Tmp(),
		"LANG=C.UTF-8",
		"CI=true",
		"HOOKCI=1",
		"HOOKCI_RUN_ID=" + in.Run.ID,
		"HOOKCI_JOB=" + in.Job,
		"HOOKCI_SHA=" + in.Run.SHA,
		"HOOKCI_REF=" + in.Run.Ref,
		"HOOKCI_EVENT=" + in.Run.Event,
	}
	if in.Run.PR != nil {
		env = append(env, "HOOKCI_BASE_SHA="+in.Run.BaseSHA)
	}
	if in.ChangedFiles != "" {
		env = append(env, "HOOKCI_CHANGED_FILES="+in.ChangedFiles)
	}
	if in.CPUs > 0 {
		env = append(env, "HOOKCI_CPUS="+strconv.Itoa(int(math.Ceil(in.CPUs-1e-9))))
	}
	env = append(env, in.ProxyEnv...)
	env = append(env, in.ServiceEnv...)
	slices.Sort(env)
	return env
}
