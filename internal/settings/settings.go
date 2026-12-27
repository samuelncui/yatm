package settings

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/usertext"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrInvalid = errors.New("invalid Settings")
	ErrStored  = errors.New("stored Settings are unusable")
)

// Stored is one effective Settings value and whether the operator saved that group.
type Stored[T proto.Message] struct {
	Value   T
	Present bool
}

// PreviewDefinition supplies the Preview domain's defaults and validation without exposing
// storage concerns to the Preview module.
type PreviewDefinition struct {
	Default  func() (*entity.PreviewSettings, error)
	Validate func(*entity.PreviewSettings) error
}

type definition[T proto.Message] struct {
	key      string
	defaults func() (T, error)
	validate func(T) error
	// strip removes server-owned fields from a value before it is validated and stored.
	strip func(T)
	// attach sets server-owned fields on every value handed out.
	attach func(T)
}

// Group stores and validates one independently typed Settings value.
type Group[T proto.Message] struct {
	db         *gorm.DB
	reader     *gorm.DB
	definition definition[T]
}

// Module owns the persisted Settings groups.
type Module struct {
	db                *gorm.DB
	previewDefinition PreviewDefinition

	General Group[*entity.GeneralSettings]
	Library Group[*entity.LibrarySettings]
	Preview Group[*entity.PreviewSettings]
	Job     Group[*entity.JobSettings]
	Device  DeviceGroup

	Compression Group[*entity.CompressionSettings]
}

type row struct {
	Key   string `gorm:"primaryKey;type:varchar(128)"`
	Value []byte `gorm:"type:bytes;not null"`
}

func (row) TableName() string { return "settings" }

// New constructs the concrete Settings module over the Catalog database.
func New(db *gorm.DB, preview PreviewDefinition) *Module {
	module := &Module{db: db, previewDefinition: preview}
	module.General = newGroup(db, definition[*entity.GeneralSettings]{
		key: "general",
		defaults: func() (*entity.GeneralSettings, error) {
			return &entity.GeneralSettings{ConfirmRemove: true}, nil
		},
	})
	module.Library = newGroup(db, definition[*entity.LibrarySettings]{
		key: "library",
		defaults: func() (*entity.LibrarySettings, error) {
			return &entity.LibrarySettings{IncludeFilesWithoutVersions: true}, nil
		},
	})
	module.Preview = newGroup(db, definition[*entity.PreviewSettings]{
		key: "preview",
		defaults: func() (*entity.PreviewSettings, error) {
			if preview.Default == nil {
				return nil, fmt.Errorf("Preview Settings defaults are not configured")
			}
			return preview.Default()
		},
		validate: preview.Validate,
	})
	module.Job = newGroup(db, definition[*entity.JobSettings]{
		key: "jobs",
		defaults: func() (*entity.JobSettings, error) {
			return &entity.JobSettings{Execution: DefaultJobExecution()}, nil
		},
		validate: ValidateJob,
	})
	module.Device.Group = newGroup(db, definition[*entity.DeviceSettings]{
		key:      "devices",
		defaults: func() (*entity.DeviceSettings, error) { return &entity.DeviceSettings{}, nil },
		validate: ValidateDevice,
		strip:    func(value *entity.DeviceSettings) { value.BuiltinReadParameters, value.BuiltinCompression = nil, nil },
		attach: func(value *entity.DeviceSettings) {
			value.BuiltinReadParameters, value.BuiltinCompression = BuiltinTapeReadParameters(), BuiltinCompression()
		},
	})
	module.Compression = newGroup(db, definition[*entity.CompressionSettings]{
		key:      "compression",
		defaults: func() (*entity.CompressionSettings, error) { return &entity.CompressionSettings{}, nil },
		validate: ValidateCompression,
		strip:    stripCompression,
		attach:   attachCompression,
	})
	return module
}

func newGroup[T proto.Message](db *gorm.DB, definition definition[T]) Group[T] {
	return Group[T]{db: db, definition: definition}
}

// WithDB binds the same typed definitions to a transaction-scoped database handle.
func (m *Module) WithDB(db *gorm.DB) *Module {
	return New(db, m.previewDefinition)
}

// LibraryReader returns the Library group's reader, bound to tx when one is given.
func (m *Module) LibraryReader(tx *gorm.DB) func(context.Context) (*entity.LibrarySettings, error) {
	if tx == nil {
		return m.Library.Current
	}
	return m.WithDB(tx).Library.Current
}

// NewWithCatalog keeps committed Settings reads off the Catalog writer connection.
func NewWithCatalog(write, read *gorm.DB, preview PreviewDefinition) *Module {
	module := New(write, preview)
	module.General.reader, module.Library.reader, module.Preview.reader, module.Job.reader, module.Device.Group.reader, module.Compression.reader = read, read, read, read, read, read
	return module
}

// AutoMigrate installs the Settings row store after the Catalog format has been admitted.
func (m *Module) AutoMigrate() error {
	if err := m.db.AutoMigrate(&row{}); err != nil {
		return fmt.Errorf("migrate Settings storage failed, %w", err)
	}
	return nil
}

// Current returns one independent effective value without persistence metadata.
func (g Group[T]) Current(ctx context.Context) (T, error) {
	stored, err := g.Read(ctx)
	return stored.Value, err
}

// Read returns one independent effective value and whether a stored replacement exists.
func (g Group[T]) Read(ctx context.Context) (Stored[T], error) {
	// A missing row resolves to validated defaults without turning a read into a write.
	var stored row
	reader := g.reader
	if reader == nil {
		reader = g.db
	}
	result := reader.WithContext(ctx).Where(&row{Key: g.definition.key}).Limit(1).Find(&stored)
	if result.Error != nil {
		return Stored[T]{}, fmt.Errorf("read %s Settings failed, %w", g.definition.key, result.Error)
	}
	if result.RowsAffected == 0 {
		value, defaultErr := g.definition.defaults()
		if defaultErr != nil {
			return Stored[T]{}, fmt.Errorf("build %s Settings defaults failed, %w", g.definition.key, defaultErr)
		}
		if validateErr := g.validate(value); validateErr != nil {
			return Stored[T]{}, fmt.Errorf("%w, group=%s defaults: %v", ErrStored, g.definition.key, validateErr)
		}
		return Stored[T]{Value: g.output(value)}, nil
	}

	// Stored values are complete authoritative documents; malformed values never become defaults.
	// Fields retired by an earlier build are ignored, and the next save omits them.
	value, err := g.definition.defaults()
	if err != nil {
		return Stored[T]{}, fmt.Errorf("build %s Settings value failed, %w", g.definition.key, err)
	}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(stored.Value, value); err != nil {
		return Stored[T]{}, fmt.Errorf("%w, group=%s: %v", ErrStored, g.definition.key, err)
	}
	if err := g.validate(value); err != nil {
		return Stored[T]{}, fmt.Errorf("%w, group=%s: %v", ErrStored, g.definition.key, err)
	}
	return Stored[T]{Value: g.output(value), Present: true}, nil
}

// Save validates and atomically replaces one complete Settings group.
func (g Group[T]) Save(ctx context.Context, value T) (T, error) {
	// Validate an isolated value before replacing the group.
	if isNil(value) {
		var zero T
		return zero, fmt.Errorf("%w, group=%s is missing", ErrInvalid, g.definition.key)
	}
	next := clone(value)
	if g.definition.strip != nil {
		g.definition.strip(next)
	}
	if err := g.validate(next); err != nil {
		var zero T
		return zero, fmt.Errorf("%w, group=%s: %w", ErrInvalid, g.definition.key, err)
	}
	data, err := (protojson.MarshalOptions{EmitUnpopulated: true}).Marshal(next)
	if err != nil {
		var zero T
		return zero, fmt.Errorf("encode %s Settings failed, %w", g.definition.key, err)
	}

	// One upsert publishes the complete group; this local single-operator surface is last-write-wins.
	result := g.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "key"}},
		DoUpdates: clause.AssignmentColumns([]string{"value"}),
	}).Create(&row{Key: g.definition.key, Value: data})
	if result.Error != nil {
		var zero T
		return zero, fmt.Errorf("save %s Settings failed, %w", g.definition.key, result.Error)
	}
	return g.output(next), nil
}

// output returns an independent copy with the group's server-owned fields attached.
func (g Group[T]) output(value T) T {
	out := clone(value)
	if g.definition.attach != nil {
		g.definition.attach(out)
	}
	return out
}

func (g Group[T]) validate(value T) error {
	if isNil(value) {
		return fmt.Errorf("value is missing")
	}
	if g.definition.validate != nil {
		return g.definition.validate(value)
	}
	return nil
}

func isNil[T proto.Message](value T) bool {
	ref := reflect.ValueOf(value)
	return !ref.IsValid() || ref.IsNil()
}

func clone[T proto.Message](value T) T {
	return proto.Clone(value).(T)
}

// DefaultJobExecution returns the pipeline limits used before the operator saves the group. The disk turn
// comes from the transfer layer's BenchmarkScheduler, among candidates of 32 to 512 MiB. The buffer memory
// carries an LTO-5 Tape at full speed through a stop of 5 to 7 seconds.
func DefaultJobExecution() *entity.JobExecutionSettings {
	return &entity.JobExecutionSettings{
		ReadBatch: 256, ReadBufferMax: 4096, WriteBufferMax: 4096, WriteBatchSize: 256, FlushIntervalMs: 1000,
		DiskTurnMib: 64, BufferMemoryMib: 1024,
	}
}

// The range of each limit of a Job attempt.
const (
	MaxJobBufferItems     = 1_000_000
	MinJobFlushIntervalMs = 100
	MaxDiskTurnMib        = 1024
	MinBufferMemoryMib    = 32
	MaxBufferMemoryMib    = 65536
	// MinBufferTurns is how many disk turns the buffer memory holds at least.
	MinBufferTurns = 4
)

// ValidateJob rejects limits that an attempt cannot run with.
func ValidateJob(value *entity.JobSettings) error {
	// Each pipeline limit stays within what the transfer engine can run with.
	settings := value.GetExecution()
	if settings.GetReadBatch() < 1 {
		return usertext.With(fmt.Errorf("Job execution read batch must be at least 1"), "Manifest batch (items) is too small. Set it to 1 or more.")
	}
	if settings.GetReadBufferMax() < 1 || settings.GetReadBufferMax() > MaxJobBufferItems {
		return usertext.With(fmt.Errorf("Job execution read buffer must be between 1 and %d", MaxJobBufferItems), "Queued read items is out of range. Set it from 1 to %d.", MaxJobBufferItems)
	}
	if settings.GetWriteBufferMax() < 1 || settings.GetWriteBufferMax() > MaxJobBufferItems {
		return usertext.With(fmt.Errorf("Job execution write buffer must be between 1 and %d", MaxJobBufferItems), "Queued results is out of range. Set it from 1 to %d.", MaxJobBufferItems)
	}
	if settings.GetWriteBatchSize() < 1 {
		return usertext.With(fmt.Errorf("Job execution write batch must be at least 1"), "Results per update is too small. Set it to 1 or more.")
	}
	if settings.GetWriteBatchSize() > settings.GetWriteBufferMax() {
		return usertext.With(fmt.Errorf("Job execution write batch must not exceed the write buffer"), "Results per update is larger than Queued results. Decrease it, or increase Queued results.")
	}
	if settings.GetFlushIntervalMs() < MinJobFlushIntervalMs {
		return usertext.With(fmt.Errorf("Job execution flush interval must be at least %d milliseconds", MinJobFlushIntervalMs), "Result flush interval (ms) is too small. Set it to %d or more.", MinJobFlushIntervalMs)
	}
	if settings.GetDiskTurnMib() < 1 || settings.GetDiskTurnMib() > MaxDiskTurnMib {
		return usertext.With(fmt.Errorf("Job execution disk turn must be between 1 and %d MiB", MaxDiskTurnMib), "Disk turn (MiB) is out of range. Set it from 1 to %d.", MaxDiskTurnMib)
	}
	if settings.GetBufferMemoryMib() < MinBufferMemoryMib || settings.GetBufferMemoryMib() > MaxBufferMemoryMib {
		return usertext.With(fmt.Errorf("Job execution buffer memory must be between %d and %d MiB", MinBufferMemoryMib, MaxBufferMemoryMib), "Buffer memory (MiB) is out of range. Set it from %d to %d.", MinBufferMemoryMib, MaxBufferMemoryMib)
	}
	if settings.GetBufferMemoryMib() < MinBufferTurns*settings.GetDiskTurnMib() {
		return usertext.With(fmt.Errorf("Job execution buffer memory must hold at least four disk turns"), "Buffer memory (MiB) is too small. Set it to four times Disk turn (MiB) or more.")
	}
	return nil
}
