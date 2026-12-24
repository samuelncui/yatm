package executor

import (
	"context"
	"fmt"
	"sync"

	"github.com/samuelncui/yatm/entity"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	"gorm.io/gorm"
)

// Runner owns the common lifecycle of one typed Job implementation.
type Runner interface {
	Index(ctx context.Context) error
	Phase() entity.JobPhase
	Close() error
	Logger() *logrus.Logger
	// SetActive keeps the runner's file resources open for an admitted attempt, or releases the
	// idle ones between attempts.
	SetActive(active bool) error
}

// RunnerFactory opens the typed runner for an existing Job Bundle.
type RunnerFactory func(ctx context.Context, exe *Executor, job *Job) (Runner, error)

// JobServiceRegistrar registers the typed public service for a Job implementation.
type JobServiceRegistrar func(server grpc.ServiceRegistrar, exe *Executor)

// JobFacts are the per-kind facts the Executor reads for a registered Job kind.
type JobFacts struct {
	// ReadyOperations marks a kind whose manifest is complete at READY and whose operation started
	// there returns the Job to READY when it fails or is canceled, for another Media choice: Archive
	// and Restore.
	ReadyOperations bool
	// ManifestTable names the Job bundle table that holds the kind's manifest rows; it is empty for a
	// kind whose results live outside the bundle database.
	ManifestTable string
	// ParityScratch marks a kind whose Jobs keep intermediate results in the parity-shard scratch
	// directory, which go with the Job: Restore.
	ParityScratch bool
	// ConfigRequired marks a kind whose bundle always carries its config row; any other kind
	// carries it only while preparing.
	ConfigRequired bool
	// TargetName names what a Job of the kind is about, from the parameters in its own bundle and the
	// Library; nil means the kind has no such name.
	TargetName func(ctx context.Context, exe *Executor, bundle *gorm.DB) string
}

type jobType struct {
	facts           JobFacts
	newRunner       RunnerFactory
	registerService JobServiceRegistrar
}

var jobTypes = struct {
	sync.RWMutex
	values map[entity.JobKind]jobType
}{values: make(map[entity.JobKind]jobType, 2)}

// RegisterJobType pairs one Job kind with its facts, runner and public gRPC service.
func RegisterJobType(kind entity.JobKind, facts JobFacts, factory RunnerFactory, registerService JobServiceRegistrar) {
	jobTypes.Lock()
	defer jobTypes.Unlock()

	// Reject incomplete or duplicate registrations during package initialization.
	if factory == nil {
		panic(fmt.Sprintf("register job type with nil factory, kind=%s", kind))
	}
	if registerService == nil {
		panic(fmt.Sprintf("register job type with nil service, kind=%s", kind))
	}
	if _, exists := jobTypes.values[kind]; exists {
		panic(fmt.Sprintf("register duplicate job type, kind=%s", kind))
	}

	// Keep the runner and its public service as one Job type registration.
	jobTypes.values[kind] = jobType{facts: facts, newRunner: factory, registerService: registerService}
}

// jobFactsOf returns the facts of a registered kind; an unregistered kind reports false.
func jobFactsOf(kind entity.JobKind) (JobFacts, bool) {
	jobTypes.RLock()
	registered, ok := jobTypes.values[kind]
	jobTypes.RUnlock()
	return registered.facts, ok
}

func getRunnerFactory(kind entity.JobKind) (RunnerFactory, error) {
	jobTypes.RLock()
	factory := jobTypes.values[kind].newRunner
	jobTypes.RUnlock()

	if factory == nil {
		return nil, fmt.Errorf("job runner is not registered, kind=%s", kind)
	}
	return factory, nil
}

// RegisterJobServices registers the gRPC service paired with every Job runner type.
func (e *Executor) RegisterJobServices(server grpc.ServiceRegistrar) {
	// Snapshot registrations without invoking external code under the registry lock.
	jobTypes.RLock()
	registrars := make([]JobServiceRegistrar, 0, len(jobTypes.values))
	for _, registered := range jobTypes.values {
		registrars = append(registrars, registered.registerService)
	}
	jobTypes.RUnlock()

	// Register every typed service before the gRPC server starts serving.
	for _, register := range registrars {
		register(server, e)
	}
}
