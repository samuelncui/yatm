package device

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"
)

type deviceProviderFixture struct {
	lock                                   sync.Mutex
	identity                               tape.Identity
	identities                             map[string]tape.Identity
	resolveErr                             error
	onResolve                              func(string)
	ownershipErr                           error
	report                                 *entity.InspectDeviceResponse
	inspectErr                             error
	cancelInspection                       context.CancelFunc
	resolves, ownershipChecks, inspections int
}

func (p *deviceProviderFixture) Resolve(device string) (tape.Identity, error) {
	p.lock.Lock()
	defer p.lock.Unlock()
	p.resolves++
	identity := p.identity
	if p.identities != nil {
		identity = p.identities[device]
	}
	identity.Configured = device
	err := p.resolveErr
	if p.onResolve != nil {
		p.onResolve(device)
	}
	return identity, err
}

func (p *deviceProviderFixture) CheckOwnership(context.Context, tape.Identity) error {
	p.lock.Lock()
	defer p.lock.Unlock()
	p.ownershipChecks++
	return p.ownershipErr
}

func (p *deviceProviderFixture) Inspect(context.Context, tape.Identity) (*entity.InspectDeviceResponse, error) {
	p.lock.Lock()
	defer p.lock.Unlock()
	p.inspections++
	if p.cancelInspection != nil {
		p.cancelInspection()
	}
	if p.report == nil {
		return nil, p.inspectErr
	}
	return proto.Clone(p.report).(*entity.InspectDeviceResponse), p.inspectErr
}

func (p *deviceProviderFixture) Open(tape.Identity) (tape.Transport, error) {
	return nil, tape.ErrUnsupported
}

func deviceFixture() (*tapeFixture, *deviceProviderFixture) {
	devices := []string{"/dev/st0", "/dev/sg0", "/dev/nst0"}
	queue := NewQueue()
	tapes := NewTapes(queue, devices, TapeScripts{}, "")
	provider := &deviceProviderFixture{identity: tape.Identity{Key: "/sys/scsi/drive0", SG: "/dev/sg0", Aliases: devices}, report: &entity.InspectDeviceResponse{}}
	tapes.UseProvider(provider)
	return &tapeFixture{Tapes: tapes, queue: queue}, provider
}

// tapeFixture is the Tapes under test with the attempts that lease them.
type tapeFixture struct {
	*Tapes
	queue    *Queue
	attempts map[int64]*Leases
}

// beginAttempt starts the leases of one attempt.
func (f *tapeFixture) beginAttempt(id int64) *Leases {
	if f.attempts == nil {
		f.attempts = make(map[int64]*Leases)
	}
	f.attempts[id] = f.queue.NewLeases()
	return f.attempts[id]
}

func (f *tapeFixture) endAttempt(id int64) { f.attempts[id].Release() }

// AcquireTapeDevice leases device for the attempt.
func (f *tapeFixture) AcquireTapeDevice(ctx context.Context, id int64, device string, onWait func()) error {
	return f.Acquire(ctx, f.attempts[id], device, onWait)
}

// ListAvailableDevices lists the configured drives that are not busy.
func (f *tapeFixture) ListAvailableDevices() []string {
	var devices []string
	for _, summary := range f.List(context.Background()) {
		if !summary.Busy {
			devices = append(devices, summary.Device)
		}
	}
	return devices
}

func TestDeviceAliasesShareQueuedAndPassiveLeases(t *testing.T) {
	// All configured aliases identify one physical resource while preserving their display names.
	exe, provider := deviceFixture()
	summaries := exe.List(context.Background())
	require.Len(t, summaries, 3)
	require.Equal(t, "/dev/nst0", summaries[0].Device)
	require.Equal(t, "/dev/sg0", summaries[1].Device)
	require.Equal(t, "/dev/st0", summaries[2].Device)
	require.Zero(t, provider.inspections)
	require.Zero(t, provider.ownershipChecks)
	exe.beginAttempt(1)
	exe.beginAttempt(2)
	t.Cleanup(func() { exe.endAttempt(1); exe.endAttempt(2) })
	require.NoError(t, exe.AcquireTapeDevice(context.Background(), 1, "/dev/nst0", nil))
	require.NoError(t, exe.AcquireTapeDevice(context.Background(), 1, "/dev/sg0", func() { t.Error("aliases must reuse one attempt lease") }))
	require.True(t, exe.attempts[1].Holds(TapeKey("/sys/scsi/drive0")))
	require.Len(t, exe.attempts[1].held, 1, "the aliases share exactly one lease")

	// A queued Job waits; passive inspection reports contention without entering raw discovery.
	waiting := make(chan struct{})
	waitingCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	var group errgroup.Group
	defer func() { cancel(); _ = group.Wait() }()
	group.Go(func() error {
		return exe.AcquireTapeDevice(waitingCtx, 2, "/dev/st0", func() { close(waiting) })
	})
	select {
	case <-waiting:
	case <-waitingCtx.Done():
		t.Fatal("Job did not queue behind its alias lease")
	}
	reply, err := exe.InspectDevice(context.Background(), "/dev/sg0")
	require.NoError(t, err)
	require.Equal(t, entity.DeviceReason_DEVICE_REASON_BUSY, reply.Reason)
	require.True(t, reply.Device.Busy)
	require.Nil(t, reply.ObservedAtNs)
	require.Zero(t, provider.inspections)
	require.Zero(t, provider.ownershipChecks)
	for _, summary := range exe.List(context.Background()) {
		require.True(t, summary.Busy)
	}

	// Settlement hands the same resource to the waiting alias before later requests can take it.
	exe.endAttempt(1)
	require.NoError(t, group.Wait())
	require.Empty(t, exe.ListAvailableDevices())
	exe.endAttempt(2)
	require.Len(t, exe.ListAvailableDevices(), 3)
}

func TestDeviceReleaseUsesCapturedCanonicalKey(t *testing.T) {
	// The short request owns the resolved resource even if subsequent passive resolution fails.
	exe, provider := deviceFixture()
	release, acquired, err := exe.TryAcquire("/dev/nst0")
	require.NoError(t, err)
	require.True(t, acquired)
	provider.identity = tape.Identity{}
	provider.resolveErr = errors.New("sysfs unavailable")
	before := provider.resolves
	release()
	require.Equal(t, before, provider.resolves, "release must not re-resolve the device")
	require.False(t, exe.queue.Held(TapeKey("/sys/scsi/drive0")))
	require.Len(t, exe.ListAvailableDevices(), 3)
}

func TestUnusableTapeCleanupRetainsAliases(t *testing.T) {
	// The physical lease the attempt took stays retained under every configured alias.
	exe, provider := deviceFixture()
	exe.beginAttempt(1)
	require.NoError(t, exe.AcquireTapeDevice(context.Background(), 1, "/dev/nst0", nil))
	exe.Open(exe.attempts[1], "/dev/nst0", logrus.New()).keepUnavailable()
	exe.endAttempt(1)

	// Lifetime-retained exclusion stays visible under aliases, and inspection sends no commands.
	for _, summary := range exe.List(context.Background()) {
		require.True(t, summary.Busy)
		require.Contains(t, summary.Detail, "could not release this device")
	}
	reply, err := exe.InspectDevice(context.Background(), "/dev/sg0")
	require.NoError(t, err)
	require.Equal(t, entity.DeviceReason_DEVICE_REASON_BUSY, reply.Reason)
	require.Zero(t, provider.inspections)
	require.Zero(t, provider.ownershipChecks)
}

func TestDeviceInspectionAllowlistAndNativeFallback(t *testing.T) {
	// Unconfigured and canceled requests do not resolve, lease or inspect a device.
	exe, provider := deviceFixture()
	_, err := exe.InspectDevice(context.Background(), "/dev/not-configured")
	require.ErrorContains(t, err, "not configured")
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = exe.InspectDevice(canceled, "/dev/nst0")
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, provider.resolves)

	// Missing raw facts leave a typed unavailable report and permit the existing LTFS request path.
	provider.identity = tape.Identity{}
	provider.resolveErr = errors.New("raw sysfs information unavailable")
	reply, err := exe.InspectDevice(context.Background(), "/dev/nst0")
	require.NoError(t, err)
	require.Equal(t, entity.DeviceReason_DEVICE_REASON_TRANSPORT_UNAVAILABLE, reply.Reason)
	require.Nil(t, reply.ObservedAtNs)
	require.Zero(t, provider.inspections)
	release, acquired, err := exe.TryAcquire("/dev/nst0")
	require.NoError(t, err)
	require.True(t, acquired)
	release()
}

func TestDeviceInspectionOwnershipFailuresDoNotIssueCommands(t *testing.T) {
	for _, test := range []struct {
		name   string
		err    error
		reason entity.DeviceReason
		busy   bool
	}{
		{name: "external holder", err: tape.ErrBusy, reason: entity.DeviceReason_DEVICE_REASON_BUSY, busy: true},
		{name: "missing tool", err: tape.ErrMissingTool, reason: entity.DeviceReason_DEVICE_REASON_MISSING_TOOL},
		{name: "permission", err: os.ErrPermission, reason: entity.DeviceReason_DEVICE_REASON_PERMISSION},
		{name: "unknown owner", err: tape.ErrOwnershipUnknown, reason: entity.DeviceReason_DEVICE_REASON_OWNERSHIP_UNCERTAIN},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Ownership failures prevent SCSI discovery while leaving ordinary native lease acquisition available.
			exe, provider := deviceFixture()
			provider.ownershipErr = fmt.Errorf("ownership check: %w", test.err)
			reply, err := exe.InspectDevice(context.Background(), "/dev/nst0")
			require.NoError(t, err)
			require.Equal(t, test.reason, reply.Reason)
			require.Equal(t, test.busy, reply.Device.Busy)
			require.Zero(t, provider.inspections)
			require.Equal(t, 1, provider.ownershipChecks)
			require.Len(t, exe.ListAvailableDevices(), 3)
		})
	}
}

func TestDeviceInspectionKeepsObservationsAndRetainsUnknownCommandOutcome(t *testing.T) {
	for _, uncertain := range []bool{false, true} {
		t.Run(fmt.Sprintf("uncertain=%t", uncertain), func(t *testing.T) {
			// The provider's drive facts survive a no-medium report; issued-command uncertainty retains exclusion.
			exe, provider := deviceFixture()
			vendor := "observed vendor"
			present := false
			provider.report = &entity.InspectDeviceResponse{Vendor: &vendor, Reason: entity.DeviceReason_DEVICE_REASON_NO_MEDIUM,
				Report: &entity.InspectDeviceResponse_Tape{Tape: &entity.TapeDeviceReport{MediumPresent: &present}}}
			if uncertain {
				provider.report.Reason = entity.DeviceReason_DEVICE_REASON_OWNERSHIP_UNCERTAIN
				provider.inspectErr = &tape.UncertainError{Cause: errors.New("command timeout")}
			}
			reply, err := exe.InspectDevice(context.Background(), "/dev/nst0")
			require.NoError(t, err)
			require.Equal(t, vendor, reply.GetVendor())
			require.False(t, reply.GetTape().GetMediumPresent())
			require.Equal(t, "/dev/nst0", reply.Device.Device)
			require.Equal(t, uncertain, reply.Device.Busy)
			require.Equal(t, 1, provider.inspections)

			// A retained key blocks every configured alias without another raw observation.
			if uncertain {
				again, err := exe.InspectDevice(context.Background(), "/dev/sg0")
				require.NoError(t, err)
				require.Equal(t, entity.DeviceReason_DEVICE_REASON_BUSY, again.Reason)
				require.Equal(t, 1, provider.inspections)
				for _, summary := range exe.List(context.Background()) {
					require.Contains(t, summary.Detail, "did not confirm its last command")
				}
			} else {
				require.Len(t, exe.ListAvailableDevices(), 3)
			}
		})
	}
}

func TestPartialRawResolutionStillUnifiesNativeTapeAliases(t *testing.T) {
	// A known SCSI identity remains usable for exclusion even when raw SG facts are incomplete.
	exe, provider := deviceFixture()
	provider.resolveErr = errors.New("SG aliases unavailable")
	release, acquired, err := exe.TryAcquire("/dev/nst0")
	require.NoError(t, err)
	require.True(t, acquired)
	_, acquired, err = exe.TryAcquire("/dev/sg0")
	require.NoError(t, err)
	require.False(t, acquired)

	// Busy inspection never treats optional raw failure as permission to bypass the native lease.
	reply, err := exe.InspectDevice(context.Background(), "/dev/st0")
	require.NoError(t, err)
	require.Equal(t, entity.DeviceReason_DEVICE_REASON_BUSY, reply.Reason)
	require.Zero(t, provider.inspections)
	release()
	require.Len(t, exe.ListAvailableDevices(), 3)
}

func TestDeviceIdentityRebindsBetweenFreeOperations(t *testing.T) {
	// Previously distinct configured names can identify the same drive on their next free operation.
	exe, provider := deviceFixture()
	exe.Tapes.devices = []string{"/dev/tape-a", "/dev/tape-b"}
	provider.identities = map[string]tape.Identity{
		"/dev/tape-a": {Key: "/sys/scsi/drive0"},
		"/dev/tape-b": {Key: "/sys/scsi/drive1"},
	}
	release, acquired, err := exe.TryAcquire("/dev/tape-a")
	require.NoError(t, err)
	require.True(t, acquired)
	release()
	provider.identities["/dev/tape-a"] = tape.Identity{Key: "/sys/scsi/drive1"}

	// Rebinding must exclude a second alias instead of leaving the first name on its stale resource.
	release, acquired, err = exe.TryAcquire("/dev/tape-a")
	require.NoError(t, err)
	require.True(t, acquired)
	defer release()
	otherRelease, acquired, err := exe.TryAcquire("/dev/tape-b")
	if otherRelease != nil {
		defer otherRelease()
	}
	require.NoError(t, err)
	require.False(t, acquired)
}

func TestDeviceInspectionRebindsReleasedAccessIdentity(t *testing.T) {
	// A completed operation does not permanently bind the configured name to its old identity.
	exe, provider := deviceFixture()
	release, acquired, err := exe.TryAcquire("/dev/nst0")
	require.NoError(t, err)
	require.True(t, acquired)
	release()
	provider.identity.Key = "/sys/scsi/replacement"

	// A fresh free operation uses the observed replacement identity for inspection and exclusion.
	reply, err := exe.InspectDevice(context.Background(), "/dev/nst0")
	require.NoError(t, err)
	require.Equal(t, entity.DeviceReason_DEVICE_REASON_UNSPECIFIED, reply.Reason)
	require.Equal(t, 1, provider.ownershipChecks)
	require.Equal(t, 1, provider.inspections)
}

func TestDeviceInspectionCancellationReleasesOnlyKnownOutcomes(t *testing.T) {
	for _, uncertain := range []bool{false, true} {
		t.Run(fmt.Sprintf("uncertain=%t", uncertain), func(t *testing.T) {
			// Cancellation after an issued command releases only a known completed outcome.
			exe, provider := deviceFixture()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			provider.cancelInspection = cancel
			provider.inspectErr = context.Canceled
			if uncertain {
				provider.inspectErr = &tape.UncertainError{Cause: context.Canceled}
			}
			reply, err := exe.InspectDevice(ctx, "/dev/nst0")
			if uncertain {
				require.NoError(t, err)
				require.True(t, reply.Device.Busy)
			} else {
				require.ErrorIs(t, err, context.Canceled)
				require.Nil(t, reply)
			}

			// The retained result excludes every alias; a known cancellation leaves LTFS admission free.
			release, acquired, err := exe.TryAcquire("/dev/sg0")
			if release != nil {
				defer release()
			}
			require.NoError(t, err)
			require.Equal(t, !uncertain, acquired)
			require.Equal(t, 1, provider.inspections)
		})
	}
}

func TestDeviceResolutionFailuresPreserveTypedReasonsAndNativeAdmission(t *testing.T) {
	for _, test := range []struct {
		name   string
		err    error
		reason entity.DeviceReason
	}{
		{name: "permission", err: os.ErrPermission, reason: entity.DeviceReason_DEVICE_REASON_PERMISSION},
		{name: "unsupported", err: tape.ErrUnsupported, reason: entity.DeviceReason_DEVICE_REASON_UNSUPPORTED},
		{name: "missing identity", err: os.ErrNotExist, reason: entity.DeviceReason_DEVICE_REASON_TRANSPORT_UNAVAILABLE},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Passive identity failures report their known cause without issuing ownership or raw commands.
			exe, provider := deviceFixture()
			provider.identity = tape.Identity{}
			provider.resolveErr = fmt.Errorf("resolve failed: %w", test.err)
			reply, err := exe.InspectDevice(context.Background(), "/dev/nst0")
			require.NoError(t, err)
			require.Equal(t, test.reason, reply.Reason)
			require.Nil(t, reply.ObservedAtNs)
			require.Zero(t, provider.ownershipChecks)
			require.Zero(t, provider.inspections)

			// Raw discovery failure never changes configured LTFS adapter admission.
			release, acquired, err := exe.TryAcquire("/dev/nst0")
			require.NoError(t, err)
			require.True(t, acquired)
			release()
		})
	}
}

func TestTapeQueueCallbacksRunOutsideAdmissionLocks(t *testing.T) {
	// A queued admission publishes its waiting phase without holding the resolution lock or its leases.
	exe, _ := deviceFixture()
	release, acquired, err := exe.TryAcquire("/dev/nst0")
	require.NoError(t, err)
	require.True(t, acquired)
	defer release()
	leases := exe.beginAttempt(1)
	t.Cleanup(func() { exe.endAttempt(1) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	waiting := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- exe.Acquire(ctx, leases, "/dev/nst0", func() {
			if exe.lock.TryLock() {
				exe.lock.Unlock()
			} else {
				t.Error("queued callback still holds the resolution lock")
			}
			if leases.lock.TryLock() {
				leases.lock.Unlock()
			} else {
				t.Error("queued callback still holds the leases lock")
			}
			close(waiting)
		})
	}()
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal("queued callback did not run")
	}

	// Cancellation removes the queued admission while the original holder keeps ownership.
	cancel()
	require.ErrorIs(t, <-result, context.Canceled)
	require.False(t, leases.Holds(TapeKey("/sys/scsi/drive0")))
}
