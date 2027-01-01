package service_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type metadataConfigDriver struct {
	*defaultsDriver

	mu             sync.Mutex
	titles         []titleWrite
	titleErr       error
	configs        []runtime.ConfigChange
	configResponse *runtime.ConfigReceipt
	configErr      error
	configEntered  chan struct{}
	configGate     chan struct{}
	configCheck    func(context.Context, runtime.ConfigChange) error
	titleCheck     func(context.Context, string, string) error
}

type titleWrite struct{ sessionID, title string }

type recordingTitleDriver struct {
	*defaultsDriver
	writer *metadataConfigDriver
}

type recordingConfigDriver struct {
	*defaultsDriver
	writer *metadataConfigDriver
}

func (d *recordingTitleDriver) SetSessionTitle(ctx context.Context, id, title string) error {
	return d.writer.SetSessionTitle(ctx, id, title)
}

func (d *recordingConfigDriver) SetSessionConfig(ctx context.Context, id string, change runtime.ConfigChange) (runtime.ConfigReceipt, error) {
	return d.writer.SetSessionConfig(ctx, id, change)
}

func (d *metadataConfigDriver) SetSessionTitle(ctx context.Context, id, title string) error {
	d.mu.Lock()
	check := d.titleCheck
	d.mu.Unlock()
	if check != nil {
		if err := check(ctx, id, title); err != nil {
			return err
		}
	}
	d.mu.Lock()
	d.titles = append(d.titles, titleWrite{id, title})
	err := d.titleErr
	d.mu.Unlock()
	return err
}

func (d *metadataConfigDriver) ValidateInitialInput(input runtime.Input) error {
	return runtime.ValidateInput(input)
}

func (d *metadataConfigDriver) SendPrompt(_ context.Context, _ string, _ runtime.Input) (runtime.InputReceipt, error) {
	return runtime.InputReceipt{
		Submission: "initial-input",
		Result:     agent.InputApplied,
		Acceptance: runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(true)},
	}, nil
}

func (d *metadataConfigDriver) OpenSessionWithInput(ctx context.Context, address runtime.Address, spec runtime.SessionSpec, _ runtime.Input) (runtime.SessionInfo, error) {
	native, err := d.defaultsDriver.OpenSession(ctx, address, spec)
	if err != nil {
		return native, err
	}
	native.InitialInputReceipt = &runtime.InputReceipt{
		Submission: "initial-input",
		Result:     agent.InputApplied,
		Acceptance: runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(true)},
	}
	return native, nil
}

func (d *metadataConfigDriver) SetSessionConfig(ctx context.Context, _ string, change runtime.ConfigChange) (runtime.ConfigReceipt, error) {
	d.mu.Lock()
	check := d.configCheck
	d.mu.Unlock()
	if check != nil {
		if err := check(ctx, change); err != nil {
			return runtime.ConfigReceipt{}, err
		}
	}
	d.mu.Lock()
	d.configs = append(d.configs, change)
	response := d.configResponse
	err := d.configErr
	entered, gate := d.configEntered, d.configGate
	d.mu.Unlock()
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if gate != nil {
		<-gate
	}
	if response != nil {
		return *response, err
	}
	return runtime.ConfigReceipt{
		Change:      change,
		Acceptance:  runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(true)},
		Persistence: runtime.ConfigPersistenceNotAttempted,
	}, err
}

type metadataStore struct {
	metastore.MetaStore
	mu       sync.Mutex
	failNext error
	updates  int
}

func (m *metadataStore) UpdateSession(session resource.Session) (resource.Session, error) {
	m.mu.Lock()
	m.updates++
	err := m.failNext
	m.failNext = nil
	m.mu.Unlock()
	if err != nil {
		return resource.Session{}, err
	}
	return m.MetaStore.UpdateSession(session)
}

type metadataConfigFactory struct{ driver runtimefixture.Scenario }

func (metadataConfigFactory) Validate(runtime.Config) error { return nil }

func (f metadataConfigFactory) ValidateInitialInput(input runtime.Input) error {
	return runtimefixture.ValidateInitialInput(f.driver, input)
}

func (f metadataConfigFactory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(f.driver), nil
}

func newConfigFixture(t *testing.T, features string) (*service.Service, *metadataConfigDriver, *metadataStore, *massdtest.FileStores) {
	t.Helper()
	stores, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	meta := &metadataStore{MetaStore: stores.Meta}
	driver := &metadataConfigDriver{defaultsDriver: &defaultsDriver{pipe: runtimefixture.NewOutputs(32)}}
	var implementation runtimefixture.Scenario = driver.defaultsDriver
	switch features {
	case "both":
		implementation = driver
	case "title":
		implementation = &recordingTitleDriver{defaultsDriver: driver.defaultsDriver, writer: driver}
	case "config":
		implementation = &recordingConfigDriver{defaultsDriver: driver.defaultsDriver, writer: driver}
	}
	svc := service.NewWithOptions(meta, stores.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{
		"fixture": metadataConfigFactory{driver: implementation},
	}), service.Options{})
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(cleanup))
		require.NoError(t, stores.Close())
	})
	_, err = svc.CreateRuntime(resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"},
		Spec:     resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}},
	})
	require.NoError(t, err)
	return svc, driver, meta, stores
}

func configSession(name string, annotations, labels map[string]string) resource.Session {
	return resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: name, Annotations: annotations, Labels: labels},
		Spec: resource.SessionSpec{
			RuntimeRef: "agent",
			SessionSpec: runtime.SessionSpec{
				Cwd:    "/work",
				Config: &runtime.InitialSessionConfig{Model: "initial/model", Effort: "initial/effort", PermissionPreset: agent.PermissionPresetAutoReview},
			},
		},
	}
}

func TestCreateSessionSharedMetadataAndInitialTitle(t *testing.T) {
	svc, driver, _, _ := newConfigFixture(t, "both")
	titleKey := resource.SessionTitleAnnotation
	annotations := map[string]string{titleKey: " 初始 标题 ", "note": " "}
	labels := map[string]string{"app": "demo", "example.com/tier": "gold"}
	created, err := svc.CreateSession(t.Context(), configSession("one", annotations, labels))
	require.NoError(t, err)
	require.Equal(t, annotations, created.Metadata.Annotations)
	require.Equal(t, labels, created.Metadata.Labels)
	require.Equal(t, []titleWrite{{created.Status.NativeID, " 初始 标题 "}}, driver.titles)

	read, err := svc.GetSession(resource.SessionRef{SessionID: created.Status.SessionID})
	require.NoError(t, err)
	require.Equal(t, annotations, read.Metadata.Annotations)
	require.Equal(t, labels, read.Metadata.Labels)

	runtimeValue, err := svc.CreateRuntime(resource.Runtime{
		Metadata: resource.Metadata{Name: "annotated", Annotations: map[string]string{"note": "任意"}, Labels: map[string]string{"app": "demo"}},
		Spec:     resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}},
	})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"note": "任意"}, runtimeValue.Metadata.Annotations)
	require.Equal(t, map[string]string{"app": "demo"}, runtimeValue.Metadata.Labels)
}

func TestCreateSessionTitleOutcomeDoesNotChangeCreation(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"unsupported", &runtime.OperationError{Code: "unsupported", Reason: "fixture"}},
		{"rejected", &runtime.OperationError{Code: "native_rejected", Reason: "fixture"}},
		{"unknown", &runtime.OperationError{Code: "outcome_unknown", Reason: "fixture"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, driver, _, _ := newConfigFixture(t, "title")
			driver.titleErr = tc.err
			created, err := svc.CreateSession(t.Context(), configSession("one", map[string]string{resource.SessionTitleAnnotation: "initial"}, nil))
			require.NoError(t, err)
			require.Equal(t, "initial", created.Metadata.Annotations[resource.SessionTitleAnnotation])
			require.Len(t, driver.titles, 1)
			require.Len(t, driver.opens, 1)
		})
	}
}

func TestCreateSessionTitleAttemptPreservesInitialInputReceipt(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "accepted"},
		{name: "unsupported", err: &runtime.OperationError{Code: "unsupported", Reason: "fixture"}},
		{name: "rejected", err: &runtime.OperationError{Code: "native_rejected", Reason: "fixture"}},
		{name: "unknown", err: &runtime.OperationError{Code: "outcome_unknown", Reason: "fixture"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, driver, _, _ := newConfigFixture(t, "both")
			driver.titleErr = tc.err
			input := runtime.Input{Content: []events.ContentBlock{events.Text("explicit initial input")}}
			request := configSession("one", map[string]string{resource.SessionTitleAnnotation: "initial"}, nil)
			created, err := svc.CreateSessionWithInput(t.Context(), resource.SessionCreateInput{
				Metadata:     request.Metadata,
				Spec:         request.Spec,
				InitialInput: &input,
			})
			require.NoError(t, err)
			require.Equal(t, "initial", created.Metadata.Annotations[resource.SessionTitleAnnotation])
			require.NotNil(t, created.InitialInputReceipt)
			require.Equal(t, "initial-input", created.InitialInputReceipt.Submission)
			require.Equal(t, agent.InputApplied, created.InitialInputReceipt.Result)
			require.Equal(t, runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(true)}, created.InitialInputReceipt.Acceptance)
			require.Len(t, driver.titles, 1)
		})
	}
}

func TestSessionTitleRequiresOnlyTheDefinedAnnotation(t *testing.T) {
	svc, driver, _, _ := newConfigFixture(t, "both")
	created, err := svc.CreateSession(t.Context(), configSession("plain", map[string]string{"note": "display"}, map[string]string{resource.SessionTitleAnnotation: "label-only"}))
	require.NoError(t, err)
	require.Empty(t, driver.titles)
	require.Equal(t, "label-only", created.Metadata.Labels[resource.SessionTitleAnnotation])

	result, err := svc.SetSessionConfig(t.Context(), resource.SessionRef{SessionID: created.Status.SessionID}, runtime.ConfigChange{ID: runtime.ConfigTitle, Value: "native title"})
	require.NoError(t, err)
	require.Equal(t, "native title", result.Session.Metadata.Annotations[resource.SessionTitleAnnotation])
	require.Equal(t, "label-only", result.Session.Metadata.Labels[resource.SessionTitleAnnotation])
	require.Equal(t, "display", result.Session.Metadata.Annotations["note"])
}

func TestCreateSessionRejectsInvalidTitleAndLabels(t *testing.T) {
	svc, driver, _, _ := newConfigFixture(t, "both")
	for _, title := range []string{"", " \u3000 ", "nul\x00title", "\xff"} {
		_, err := svc.CreateSession(t.Context(), configSession("invalid", map[string]string{resource.SessionTitleAnnotation: title}, nil))
		require.ErrorIs(t, err, runtime.ErrInvalidArgument)
	}
	for _, labels := range []map[string]string{
		{"Bad Key": "value"},
		{"app": "bad value"},
		{"-bad": "value"},
	} {
		_, err := svc.CreateSession(t.Context(), configSession("invalid", nil, labels))
		require.ErrorIs(t, err, runtime.ErrInvalidArgument)
	}
	require.Empty(t, driver.opens)
	require.Empty(t, driver.titles)
}

func TestSetConfigRejectsInvalidValuesBeforeNativeDispatch(t *testing.T) {
	svc, driver, _, _ := newConfigFixture(t, "both")
	created, err := svc.CreateSession(t.Context(), configSession("one", nil, nil))
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: created.Status.SessionID}
	for _, change := range []runtime.ConfigChange{
		{ID: runtime.ConfigTitle},
		{ID: runtime.ConfigTitle, Value: "nul\x00title"},
		{ID: runtime.ConfigTitle, Value: "\xff"},
		{ID: agent.ConfigModel},
		{ID: agent.ConfigModel, Value: "nul\x00model"},
		{ID: agent.ConfigEffort, Value: "\xff"},
		{ID: "future", Value: "value"},
	} {
		result, err := svc.SetSessionConfig(t.Context(), ref, change)
		require.Error(t, err, change)
		require.Equal(t, change, result.Receipt.Change)
		require.Equal(t, runtime.Bool(false), result.Receipt.Acceptance.Sent)
	}
	require.Empty(t, driver.titles)
	require.Empty(t, driver.configs)
}

func TestSetConfigTitlePersistsOnlyAfterNativeAcceptance(t *testing.T) {
	svc, driver, _, _ := newConfigFixture(t, "both")
	created, err := svc.CreateSession(t.Context(), configSession("one", map[string]string{"keep": "original"}, map[string]string{"app": "demo"}))
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: created.Status.SessionID}
	driver.titleCheck = func(_ context.Context, id, title string) error {
		if id != created.Status.NativeID || title != " 新 标题 " {
			return errors.New("unexpected native title request")
		}
		saved, err := svc.GetSession(ref)
		if err != nil {
			return err
		}
		if saved.Metadata.Annotations[resource.SessionTitleAnnotation] != "" {
			return errors.New("title was persisted before native acceptance")
		}
		return nil
	}

	first, err := svc.SetSessionConfig(t.Context(), ref, runtime.ConfigChange{ID: runtime.ConfigTitle, Value: " 新 标题 "})
	require.NoError(t, err)
	require.Equal(t, runtime.ConfigPersistenceCommitted, first.Receipt.Persistence)
	require.Equal(t, runtime.Bool(true), first.Receipt.Acceptance.NativeAccepted)
	require.Equal(t, " 新 标题 ", first.Session.Metadata.Annotations[resource.SessionTitleAnnotation])
	require.Equal(t, "original", first.Session.Metadata.Annotations["keep"])
	require.Equal(t, created.Spec, first.Session.Spec)
	require.Equal(t, created.Status, first.Session.Status)
	require.Equal(t, created.Metadata.Generation, first.Session.Metadata.Generation)
	require.Equal(t, created.Metadata.UID, first.Session.Metadata.UID)
	require.NotEqual(t, created.Metadata.ResourceVersion, first.Session.Metadata.ResourceVersion)

	driver.titleCheck = nil
	repeat, err := svc.SetSessionConfig(t.Context(), ref, runtime.ConfigChange{ID: runtime.ConfigTitle, Value: " 新 标题 "})
	require.NoError(t, err)
	require.Equal(t, runtime.ConfigPersistenceUnchanged, repeat.Receipt.Persistence)
	require.Equal(t, first.Session.Metadata.ResourceVersion, repeat.Session.Metadata.ResourceVersion)
	require.Equal(t, created.Metadata.Generation, repeat.Session.Metadata.Generation)
	require.Len(t, driver.titles, 2)

	for _, tc := range []struct {
		name     string
		titleErr error
		success  bool
		code     string
	}{
		{name: "unsupported", titleErr: &runtime.OperationError{Code: "unsupported", Reason: "fixture"}, success: true},
		{name: "rejected", titleErr: &runtime.OperationError{Code: "native_rejected", Reason: "fixture"}, code: "native_rejected"},
		{name: "unknown", titleErr: &runtime.OperationError{Code: "outcome_unknown", Reason: "fixture"}, code: "outcome_unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failureService, failureDriver, _, _ := newConfigFixture(t, "both")
			session, err := failureService.CreateSession(t.Context(), configSession("one", nil, nil))
			require.NoError(t, err)
			failureDriver.titleErr = tc.titleErr
			failureRef := resource.SessionRef{SessionID: session.Status.SessionID}
			result, err := failureService.SetSessionConfig(t.Context(), failureRef, runtime.ConfigChange{ID: runtime.ConfigTitle, Value: "next"})
			if tc.success {
				require.NoError(t, err)
				require.Equal(t, "unsupported", result.Receipt.Skipped)
			} else {
				var public *runtime.OperationError
				require.ErrorAs(t, err, &public)
				require.Equal(t, tc.code, public.Code)
			}
			require.Equal(t, runtime.Acceptance{}, result.Receipt.Acceptance)
			require.Equal(t, runtime.ConfigPersistenceNotAttempted, result.Receipt.Persistence)
			saved, getErr := failureService.GetSession(failureRef)
			require.NoError(t, getErr)
			require.Empty(t, saved.Metadata.Annotations[resource.SessionTitleAnnotation])
			require.Len(t, failureDriver.titles, 1)
		})
	}

	svc, _, _, _ = newConfigFixture(t, "config")
	created, err = svc.CreateSession(t.Context(), configSession("one", nil, nil))
	require.NoError(t, err)
	result, err := svc.SetSessionConfig(t.Context(), resource.SessionRef{SessionID: created.Status.SessionID}, runtime.ConfigChange{ID: runtime.ConfigTitle, Value: "skipped"})
	require.NoError(t, err)
	require.Equal(t, "unsupported", result.Receipt.Skipped)
	require.Equal(t, runtime.Acceptance{Sent: new(false)}, result.Receipt.Acceptance)
	require.Empty(t, result.Session.Metadata.Annotations[resource.SessionTitleAnnotation])
}

func TestSetConfigPersistsModelAndEffortAfterAcceptance(t *testing.T) {
	svc, driver, meta, _ := newConfigFixture(t, "both")
	created, err := svc.CreateSession(t.Context(), configSession("one", nil, nil))
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: created.Status.SessionID}
	driver.configCheck = func(_ context.Context, change runtime.ConfigChange) error {
		saved, err := svc.GetSession(ref)
		if err != nil {
			return err
		}
		if change.ID != agent.ConfigModel || change.Value != "next/model" || saved.Spec.Config.Model != "initial/model" {
			return errors.New("model was persisted before native acceptance")
		}
		return nil
	}

	model, err := svc.SetSessionConfig(t.Context(), ref, runtime.ConfigChange{ID: agent.ConfigModel, Value: "next/model"})
	require.NoError(t, err)
	require.Equal(t, runtime.ConfigPersistenceCommitted, model.Receipt.Persistence)
	require.Equal(t, "next/model", model.Session.Spec.Config.Model)
	require.Equal(t, "initial/effort", model.Session.Spec.Config.Effort)
	require.Equal(t, agent.PermissionPresetAutoReview, model.Session.Spec.Config.PermissionPreset)
	require.Equal(t, created.Metadata.Generation+1, model.Session.Metadata.Generation)
	require.Len(t, driver.configs, 1)

	driver.configCheck = func(_ context.Context, change runtime.ConfigChange) error {
		saved, err := svc.GetSession(ref)
		if err != nil {
			return err
		}
		if change.ID != agent.ConfigModel || saved.Spec.Config.Model != "next/model" {
			return errors.New("accepted model was not persisted before the next native request")
		}
		return nil
	}
	same, err := svc.SetSessionConfig(t.Context(), ref, runtime.ConfigChange{ID: agent.ConfigModel, Value: "next/model"})
	require.NoError(t, err)
	require.Equal(t, runtime.ConfigPersistenceUnchanged, same.Receipt.Persistence)
	require.Equal(t, model.Session.Metadata.Generation, same.Session.Metadata.Generation)
	require.Len(t, driver.configs, 2)

	driver.configCheck = func(_ context.Context, change runtime.ConfigChange) error {
		saved, err := svc.GetSession(ref)
		if err != nil {
			return err
		}
		if change.ID != agent.ConfigEffort || saved.Spec.Config.Model != "next/model" || saved.Spec.Config.Effort != "initial/effort" {
			return errors.New("effort was persisted before native acceptance")
		}
		return nil
	}
	effort, err := svc.SetSessionConfig(t.Context(), ref, runtime.ConfigChange{ID: agent.ConfigEffort, Value: "next/effort"})
	require.NoError(t, err)
	require.Equal(t, runtime.ConfigPersistenceCommitted, effort.Receipt.Persistence)
	require.Equal(t, "next/effort", effort.Session.Spec.Config.Effort)
	require.Equal(t, model.Session.Metadata.Generation+1, effort.Session.Metadata.Generation)

	driver.configCheck = nil
	sameEffort, err := svc.SetSessionConfig(t.Context(), ref, runtime.ConfigChange{ID: agent.ConfigEffort, Value: "next/effort"})
	require.NoError(t, err)
	require.Equal(t, runtime.ConfigPersistenceUnchanged, sameEffort.Receipt.Persistence)
	require.Equal(t, effort.Session.Metadata.Generation, sameEffort.Session.Metadata.Generation)
	require.Len(t, driver.configs, 4)

	driver.configResponse = &runtime.ConfigReceipt{
		Acceptance: runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(false)},
	}
	result, err := svc.SetSessionConfig(t.Context(), ref, runtime.ConfigChange{ID: agent.ConfigModel, Value: "not/written"})
	var rejected *runtime.OperationError
	require.ErrorAs(t, err, &rejected)
	require.Equal(t, "native_rejected", rejected.Code)
	saved, getErr := svc.GetSession(ref)
	require.NoError(t, getErr)
	require.Equal(t, "next/model", saved.Spec.Config.Model)

	driver.configResponse = nil
	meta.failNext = errors.New("injected persistence failure")
	failed, err := svc.SetSessionConfig(t.Context(), ref, runtime.ConfigChange{ID: agent.ConfigModel, Value: "unpersisted"})
	var unavailable *runtime.OperationError
	require.ErrorAs(t, err, &unavailable)
	require.Equal(t, "unavailable", unavailable.Code)
	require.Equal(t, runtime.ConfigPersistenceFailed, failed.Receipt.Persistence)
	require.Equal(t, runtime.Bool(true), failed.Receipt.Acceptance.NativeAccepted)
	require.Len(t, driver.configs, 6, "persistence failure must not retry the native call")
	require.Equal(t, "next/model", result.Session.Spec.Config.Model)

	meta.failNext = errors.New("outcome_unknown: injected commit ambiguity")
	unknown, err := svc.SetSessionConfig(t.Context(), ref, runtime.ConfigChange{ID: agent.ConfigModel, Value: "ambiguous"})
	var uncertain *runtime.OperationError
	require.ErrorAs(t, err, &uncertain)
	require.Equal(t, "outcome_unknown", uncertain.Code)
	require.Equal(t, runtime.ConfigPersistenceUnknown, unknown.Receipt.Persistence)
	require.Len(t, driver.configs, 7)
}

func TestSetConfigTitlePersistenceFailurePreservesNativeEvidence(t *testing.T) {
	svc, driver, meta, _ := newConfigFixture(t, "both")
	created, err := svc.CreateSession(t.Context(), configSession("one", nil, nil))
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: created.Status.SessionID}
	driver.titleCheck = func(_ context.Context, _, _ string) error {
		saved, err := svc.GetSession(ref)
		if err != nil {
			return err
		}
		if saved.Metadata.Annotations[resource.SessionTitleAnnotation] != "" {
			return errors.New("title was persisted before a failed native call")
		}
		return nil
	}

	meta.failNext = errors.New("injected persistence failure")
	failed, err := svc.SetSessionConfig(t.Context(), ref, runtime.ConfigChange{ID: runtime.ConfigTitle, Value: "unpersisted title"})
	var unavailable *runtime.OperationError
	require.ErrorAs(t, err, &unavailable)
	require.Equal(t, "unavailable", unavailable.Code)
	require.Equal(t, runtime.ConfigPersistenceFailed, failed.Receipt.Persistence)
	require.Equal(t, runtime.Bool(true), failed.Receipt.Acceptance.Sent)
	require.Equal(t, runtime.Bool(true), failed.Receipt.Acceptance.NativeAccepted)
	require.Len(t, driver.titles, 1, "a persistence failure must not retry the native call")
	saved, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Empty(t, saved.Metadata.Annotations[resource.SessionTitleAnnotation])

	meta.failNext = errors.New("outcome_unknown: injected title commit ambiguity")
	unknown, err := svc.SetSessionConfig(t.Context(), ref, runtime.ConfigChange{ID: runtime.ConfigTitle, Value: "ambiguous title"})
	var uncertain *runtime.OperationError
	require.ErrorAs(t, err, &uncertain)
	require.Equal(t, "outcome_unknown", uncertain.Code)
	require.Equal(t, runtime.ConfigPersistenceUnknown, unknown.Receipt.Persistence)
	require.Equal(t, runtime.Bool(true), unknown.Receipt.Acceptance.NativeAccepted)
	require.Len(t, driver.titles, 2)
}

func TestSetConfigSerializesPerSessionAndRejectsOffline(t *testing.T) {
	svc, driver, _, _ := newConfigFixture(t, "both")
	created, err := svc.CreateSession(t.Context(), configSession("one", nil, nil))
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: created.Status.SessionID}
	driver.configEntered = make(chan struct{}, 2)
	driver.configGate = make(chan struct{})

	firstDone := make(chan error, 1)
	go func() {
		_, err := svc.SetSessionConfig(t.Context(), ref, runtime.ConfigChange{ID: agent.ConfigModel, Value: "first"})
		firstDone <- err
	}()
	select {
	case <-driver.configEntered:
	case <-time.After(time.Second):
		t.Fatal("first native config was not dispatched")
	}
	secondDone := make(chan error, 1)
	go func() {
		_, err := svc.SetSessionConfig(t.Context(), ref, runtime.ConfigChange{ID: agent.ConfigEffort, Value: "second"})
		secondDone <- err
	}()
	select {
	case <-driver.configEntered:
		t.Fatal("second native config ran before the first persisted")
	case <-time.After(50 * time.Millisecond):
	}
	close(driver.configGate)
	require.NoError(t, <-firstDone)
	require.NoError(t, <-secondDone)
	require.Equal(t, []runtime.ConfigChange{
		{ID: agent.ConfigModel, Value: "first"},
		{ID: agent.ConfigEffort, Value: "second"},
	}, driver.configs)

	_, err = svc.CloseSession(t.Context(), ref)
	require.NoError(t, err)
	_, err = svc.SetSessionConfig(t.Context(), ref, runtime.ConfigChange{ID: agent.ConfigModel, Value: "offline"})
	require.Error(t, err)
	require.Len(t, driver.configs, 2)
}

func (d *metadataConfigDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID == "" && request.InitialInput != nil {
		return d.OpenSessionWithInput(ctx, address, request.Spec, *request.InitialInput)
	}
	return d.defaultsDriver.Open(ctx, address, request)
}
