package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDeploymentIdentityBindsTrustedSingleAndFullstackProvenance(t *testing.T) {
	current := rollbackIdentityRecord("identity-app", "a", time.Date(2026, 12, 20, 1, 2, 3, 4, time.UTC))
	first, err := deploymentIdentity(current)
	if err != nil {
		t.Fatal(err)
	}
	second, err := deploymentIdentity(current)
	if err != nil || first != second || !deploymentFingerprintPattern.MatchString(first.Fingerprint) {
		t.Fatalf("identity is not deterministic: first=%+v second=%+v err=%v", first, second, err)
	}

	changed := current
	activation := current.ActivatedAt.Add(time.Nanosecond)
	changed.ActivatedAt = &activation
	changedIdentity, err := deploymentIdentity(changed)
	if err != nil || changedIdentity.Fingerprint == first.Fingerprint {
		t.Fatalf("activation identity was not bound: %+v err=%v", changedIdentity, err)
	}
	for _, mutate := range []func(*DeploymentRecord){
		func(record *DeploymentRecord) { record.Source.CommitSHA = strings.Repeat("d", 40) },
		func(record *DeploymentRecord) { record.ImageID = "sha256:" + strings.Repeat("e", 64) },
		func(record *DeploymentRecord) { record.Strategy = deploymentStrategyDockerfile },
	} {
		candidate := current
		candidate.Source = cloneDeploymentSource(current.Source)
		mutate(&candidate)
		identity, identityErr := deploymentIdentity(candidate)
		if identityErr != nil || identity.Fingerprint == first.Fingerprint {
			t.Fatalf("trusted deployment provenance was not bound: %+v err=%v", identity, identityErr)
		}
	}

	fullstack := fullstackTestRecord("identity-fullstack", "current")
	fullstack.Source = &DeploymentSourceRecord{CommitSHA: strings.Repeat("b", 40)}
	fullstack.ActivatedAt = current.ActivatedAt
	for index := range fullstack.Services {
		fullstack.Services[index].ImageID = "sha256:" + strings.Repeat(string(rune('c'+index)), 64)
	}
	fullstack = normalizeDeploymentRecord(fullstack)
	fullstackIdentity, err := deploymentIdentity(fullstack)
	if err != nil {
		t.Fatal(err)
	}
	fullstack.Services[0], fullstack.Services[1] = fullstack.Services[1], fullstack.Services[0]
	reordered, err := deploymentIdentity(fullstack)
	if err != nil || reordered != fullstackIdentity {
		t.Fatalf("full-stack identity depended on service order: %+v %+v %v", fullstackIdentity, reordered, err)
	}
}

func TestDeploymentIdentityRejectsInsufficientLegacyProvenance(t *testing.T) {
	complete := rollbackIdentityRecord("legacy-app", "d", time.Now().UTC())
	tests := []struct {
		name   string
		mutate func(*DeploymentRecord)
	}{
		{name: "source", mutate: func(record *DeploymentRecord) { record.Source = nil }},
		{name: "commit", mutate: func(record *DeploymentRecord) { record.Source.CommitSHA = "short" }},
		{name: "image", mutate: func(record *DeploymentRecord) { record.ImageID = "" }},
		{name: "activation", mutate: func(record *DeploymentRecord) { record.ActivatedAt = nil }},
		{name: "strategy", mutate: func(record *DeploymentRecord) { record.Strategy = "" }},
		{name: "unknown strategy", mutate: func(record *DeploymentRecord) { record.Strategy = "node" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			record := complete
			record.Source = cloneDeploymentSource(complete.Source)
			test.mutate(&record)
			if _, err := deploymentIdentity(record); !errors.Is(err, errDeploymentIdentityUnavailable) {
				t.Fatalf("error=%v want identity unavailable", err)
			}
		})
	}
}

func TestRollbackPlanIsAtomicTrustedAndSecretFree(t *testing.T) {
	metadata, history := installRollbackContractStores(t)
	current := rollbackIdentityRecord("plan-app", "e", time.Date(2026, 12, 20, 2, 0, 0, 0, time.UTC))
	current.EnvironmentVariables = []string{"DATABASE_URL", "PRIVATE_TOKEN"}
	previous := rollbackIdentityRecord("plan-app", "f", time.Date(2026, 12, 19, 2, 0, 0, 0, time.UTC))
	if err := metadata.Save(current); err != nil {
		t.Fatal(err)
	}
	if _, err := history.Push(previous); err != nil {
		t.Fatal(err)
	}

	plan, err := rollbackPlan(current.App)
	if err != nil || plan.App != current.App || plan.Current.CommitSHA != current.Source.CommitSHA ||
		plan.Previous.CommitSHA != previous.Source.CommitSHA ||
		plan.Current.Fingerprint == plan.Previous.Fingerprint {

		t.Fatalf("plan=%+v err=%v", plan, err)
	}
	payload, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"DATABASE_URL", "PRIVATE_TOKEN", current.RepoURL, current.Image} {
		if strings.Contains(string(payload), forbidden) {
			t.Fatalf("plan leaked %q: %s", forbidden, payload)
		}
	}
}

func TestRollbackPlanRejectsNoHistoryDetachedAndLegacy(t *testing.T) {
	metadata, history := installRollbackContractStores(t)
	current := rollbackIdentityRecord("unavailable-app", "1", time.Now().UTC())
	if err := metadata.Save(current); err != nil {
		t.Fatal(err)
	}
	if _, err := rollbackPlan(current.App); !errors.Is(err, ErrNoRollbackVersion) {
		t.Fatalf("no history error=%v", err)
	}
	previous := rollbackIdentityRecord(current.App, "2", time.Now().UTC().Add(-time.Hour))
	if _, err := history.Push(previous); err != nil {
		t.Fatal(err)
	}
	current.DatabaseDetached = true
	if err := metadata.Save(current); err != nil {
		t.Fatal(err)
	}
	if _, err := rollbackPlan(current.App); !errors.Is(err, ErrDatabaseDetached) {
		t.Fatalf("detached error=%v", err)
	}
	current.DatabaseDetached = false
	if err := metadata.Save(current); err != nil {
		t.Fatal(err)
	}
	legacy := previous
	legacy.Source = nil
	if _, err := history.Set(current.App, []DeploymentVersion{deploymentVersion(legacy)}); err != nil {
		t.Fatal(err)
	}
	if _, err := rollbackPlan(current.App); !errors.Is(err, errDeploymentIdentityUnavailable) {
		t.Fatalf("legacy error=%v", err)
	}
	legacy = previous
	legacy.Strategy = ""
	if _, err := history.Set(current.App, []DeploymentVersion{deploymentVersion(legacy)}); err != nil {
		t.Fatal(err)
	}
	versions, err := history.List(current.App)
	if err != nil {
		t.Fatal(err)
	}
	versions[0].Strategy = ""
	if _, err := history.Set(current.App, versions); err != nil {
		t.Fatal(err)
	}
	if _, err := rollbackPlan(current.App); !errors.Is(err, errDeploymentIdentityUnavailable) {
		t.Fatalf("legacy strategy fallback error=%v", err)
	}
}

func TestPreconditionedRollbackRejectsStaleCurrentPreviousAndReplay(t *testing.T) {
	metadata, history := installRollbackContractStores(t)
	current := rollbackIdentityRecord("atomic-app", "3", time.Now().UTC())
	previous := rollbackIdentityRecord(current.App, "4", current.ActivatedAt.Add(-time.Hour))
	if err := metadata.Save(current); err != nil {
		t.Fatal(err)
	}
	if _, err := history.Push(previous); err != nil {
		t.Fatal(err)
	}
	plan, err := rollbackPlan(current.App)
	if err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int64
	operation := simulatedRollbackOperation(t, metadata, history, &calls)
	staleCurrent := rollbackIdentityRecord(current.App, "5", current.ActivatedAt.Add(time.Hour))
	if err := metadata.Save(staleCurrent); err != nil {
		t.Fatal(err)
	}
	if _, _, err := rollbackDeploymentPreconditionedWithOperation(current.App,
		plan.Current.Fingerprint, plan.Previous.Fingerprint, operation); !errors.Is(err, errRollbackPreconditionChanged) {
		t.Fatalf("stale current error=%v", err)
	}
	if calls.Load() != 0 {
		t.Fatal("stale current dispatched rollback")
	}

	if err := metadata.Save(current); err != nil {
		t.Fatal(err)
	}
	stalePrevious := rollbackIdentityRecord(current.App, "6", previous.ActivatedAt.Add(-time.Hour))
	if _, err := history.Set(current.App, []DeploymentVersion{deploymentVersion(stalePrevious)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := rollbackDeploymentPreconditionedWithOperation(current.App,
		plan.Current.Fingerprint, plan.Previous.Fingerprint, operation); !errors.Is(err, errRollbackPreconditionChanged) {
		t.Fatalf("stale previous error=%v", err)
	}
	if calls.Load() != 0 {
		t.Fatal("stale previous dispatched rollback")
	}

	if _, err := history.Set(current.App, []DeploymentVersion{deploymentVersion(previous)}); err != nil {
		t.Fatal(err)
	}
	rolledBack, authorizedPrevious, err := rollbackDeploymentPreconditionedWithOperation(current.App,
		plan.Current.Fingerprint, plan.Previous.Fingerprint, operation)
	if err != nil || calls.Load() != 1 || rolledBack.Source.CommitSHA != previous.Source.CommitSHA ||
		authorizedPrevious.Fingerprint != plan.Previous.Fingerprint {

		t.Fatalf("exact rollback record=%+v identity=%+v calls=%d err=%v", rolledBack, authorizedPrevious, calls.Load(), err)
	}
	if _, _, err := rollbackDeploymentPreconditionedWithOperation(current.App,
		plan.Current.Fingerprint, plan.Previous.Fingerprint, operation); !errors.Is(err, errRollbackPreconditionChanged) {
		t.Fatalf("replay error=%v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("replay dispatched calls=%d", calls.Load())
	}
}

func TestPreconditionedRollbackValidatesResultAndPreservesApplicationAttachment(t *testing.T) {
	metadata, history := installRollbackContractStores(t)
	current := rollbackIdentityRecord("result-app", "a", time.Now().UTC())
	current.DatabaseAttachments = []DatabaseAttachmentRecord{{
		AttachmentID: "attachment-safe-id", DatabaseID: "database-safe-id",
		DisplayName: "Primary", BindingName: miniBaseBindingPrimary,
	}}
	previous := rollbackIdentityRecord(current.App, "b", current.ActivatedAt.Add(-time.Hour))
	if err := metadata.Save(current); err != nil {
		t.Fatal(err)
	}
	if _, err := history.Push(previous); err != nil {
		t.Fatal(err)
	}
	plan, err := rollbackPlan(current.App)
	if err != nil {
		t.Fatal(err)
	}
	var lockHeld bool
	operation := func(gotCurrent DeploymentRecord, versions []DeploymentVersion) (DeploymentRecord, error) {
		if deployMu.TryLock() {
			deployMu.Unlock()
			t.Fatal("precondition and rollback operation were separated by an unlocked gap")
		}
		lockHeld = true
		candidate := versions[0].RecordWithFallback(gotCurrent)
		candidate.DatabaseAttachments = cloneDatabaseAttachments(gotCurrent.DatabaseAttachments)
		activated := time.Now().UTC().Add(time.Minute)
		candidate.ActivatedAt = &activated
		if err := metadata.Save(candidate); err != nil {
			return DeploymentRecord{}, err
		}
		return candidate, nil
	}
	result, _, err := rollbackDeploymentPreconditionedWithOperation(
		current.App, plan.Current.Fingerprint, plan.Previous.Fingerprint, operation,
	)
	if err != nil || !lockHeld || len(result.DatabaseAttachments) != 1 ||
		result.DatabaseAttachments[0] != current.DatabaseAttachments[0] {
		t.Fatalf("attached result=%+v lockHeld=%t err=%v", result, lockHeld, err)
	}
	if err := metadata.Save(current); err != nil {
		t.Fatal(err)
	}

	mismatched := func(DeploymentRecord, []DeploymentVersion) (DeploymentRecord, error) {
		wrong := rollbackIdentityRecord(current.App, "c", time.Now().UTC().Add(time.Hour))
		return wrong, nil
	}
	_, _, err = rollbackDeploymentPreconditionedWithOperation(
		current.App, plan.Current.Fingerprint, plan.Previous.Fingerprint, mismatched,
	)
	if !errors.Is(err, errRollbackResultMismatch) {
		t.Fatalf("mismatched activated artifact error=%v", err)
	}

	notPersisted := func(gotCurrent DeploymentRecord, versions []DeploymentVersion) (DeploymentRecord, error) {
		candidate := versions[0].RecordWithFallback(gotCurrent)
		activated := time.Now().UTC().Add(2 * time.Minute)
		candidate.ActivatedAt = &activated
		return candidate, nil
	}
	_, _, err = rollbackDeploymentPreconditionedWithOperation(
		current.App, plan.Current.Fingerprint, plan.Previous.Fingerprint, notPersisted,
	)
	if !errors.Is(err, errRollbackResultMismatch) {
		t.Fatalf("unpersisted authorized artifact error=%v", err)
	}
}

func TestPreconditionedRollbackSerializesConcurrentDeploymentMutation(t *testing.T) {
	for iteration := 0; iteration < 20; iteration++ {
		metadata, history := installRollbackContractStores(t)
		current := rollbackIdentityRecord("race-app", "7", time.Now().UTC().Add(time.Duration(iteration)*time.Second))
		previous := rollbackIdentityRecord(current.App, "8", current.ActivatedAt.Add(-time.Hour))
		if err := metadata.Save(current); err != nil {
			t.Fatal(err)
		}
		if _, err := history.Push(previous); err != nil {
			t.Fatal(err)
		}
		plan, err := rollbackPlan(current.App)
		if err != nil {
			t.Fatal(err)
		}

		var calls atomic.Int64
		operation := func(gotCurrent DeploymentRecord, versions []DeploymentVersion) (DeploymentRecord, error) {
			currentIdentity, currentErr := deploymentIdentity(gotCurrent)
			previousIdentity, previousErr := deploymentIdentity(versions[0].RecordWithFallback(gotCurrent))
			if currentErr != nil || previousErr != nil || currentIdentity.Fingerprint != plan.Current.Fingerprint ||
				previousIdentity.Fingerprint != plan.Previous.Fingerprint {

				t.Errorf("operation received unauthorized transition")
			}
			calls.Add(1)
			if err := metadata.Save(previous); err != nil {
				return DeploymentRecord{}, err
			}
			return previous, nil
		}
		changed := rollbackIdentityRecord(current.App, "9", current.ActivatedAt.Add(time.Hour))
		start := make(chan struct{})
		var wait sync.WaitGroup
		wait.Add(2)
		var rollbackErr error
		go func() {
			defer wait.Done()
			<-start
			_, _, rollbackErr = rollbackDeploymentPreconditionedWithOperation(current.App,
				plan.Current.Fingerprint, plan.Previous.Fingerprint, operation)
		}()
		go func() {
			defer wait.Done()
			<-start
			deployMu.Lock()
			defer deployMu.Unlock()
			if err := metadata.Save(changed); err != nil {
				t.Errorf("concurrent save: %v", err)
			}
		}()
		close(start)
		wait.Wait()
		if rollbackErr != nil && !errors.Is(rollbackErr, errRollbackPreconditionChanged) {
			t.Fatalf("unexpected rollback error=%v", rollbackErr)
		}
		if calls.Load() > 1 {
			t.Fatalf("rollback dispatched %d times", calls.Load())
		}
	}
}

func TestMiniAIRollbackRoutesArePrivateStrictAndSafe(t *testing.T) {
	metadata, history := installRollbackContractStores(t)
	current := rollbackIdentityRecord("route-app", "a", time.Now().UTC())
	previous := rollbackIdentityRecord(current.App, "b", current.ActivatedAt.Add(-time.Hour))
	if err := metadata.Save(current); err != nil {
		t.Fatal(err)
	}
	if _, err := history.Push(previous); err != nil {
		t.Fatal(err)
	}
	handler := securityMiddleware(routes())

	request := httptest.NewRequest(http.MethodGet,
		"http://localhost:9000/internal/miniai/deployments/route-app/rollback-plan", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("plan status=%d headers=%v body=%s", response.Code, response.Header(), response.Body.String())
	}
	var plan miniAIRollbackPlanResponse
	if err := json.Unmarshal(response.Body.Bytes(), &plan); err != nil || plan.App != current.App {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
	identityRequest := httptest.NewRequest(http.MethodGet,
		"http://localhost:9000/internal/miniai/deployments/route-app/identity", nil)
	identityResponse := httptest.NewRecorder()
	handler.ServeHTTP(identityResponse, identityRequest)
	if identityResponse.Code != http.StatusOK ||
		identityResponse.Header().Get("Cache-Control") != "no-store" {

		t.Fatalf("identity status=%d headers=%v body=%s", identityResponse.Code,
			identityResponse.Header(), identityResponse.Body.String())
	}
	var observed miniAIDeploymentIdentityResponse
	if err := json.Unmarshal(identityResponse.Body.Bytes(), &observed); err != nil ||
		observed.App != current.App || observed.Current != plan.Current {

		t.Fatalf("observed identity=%+v err=%v", observed, err)
	}

	for _, test := range []struct {
		method string
		path   string
		body   string
		want   int
	}{
		{method: http.MethodHead, path: "/internal/miniai/deployments/route-app/rollback-plan", want: http.StatusMethodNotAllowed},
		{method: http.MethodHead, path: "/internal/miniai/deployments/route-app/identity", want: http.StatusMethodNotAllowed},
		{method: http.MethodHead, path: "/internal/miniai/deployments/route-app/rollback", want: http.StatusNotFound},
		{method: http.MethodGet, path: "/internal/miniai/deployments/route-app/rollback-plan?app=other", want: http.StatusBadRequest},
		{method: http.MethodGet, path: "/internal/miniai/deployments/route-app/identity?app=other", want: http.StatusBadRequest},
		{method: http.MethodPost, path: "/internal/miniai/deployments/route-app/rollback", body: `{}`, want: http.StatusConflict},
		{method: http.MethodPost, path: "/internal/miniai/deployments/route-app/rollback?retry=1", body: `{}`, want: http.StatusBadRequest},
		{method: http.MethodPost, path: "/internal/miniai/deployments/route-app/rollback", body: `{}` + `{}`, want: http.StatusBadRequest},
		{method: http.MethodPost, path: "/internal/miniai/deployments/route-app/rollback", body: `{"expectedCurrentFingerprint":"` + plan.Current.Fingerprint + `","expectedPreviousFingerprint":"` + plan.Previous.Fingerprint + `","override":"secret"}`, want: http.StatusBadRequest},
	} {
		request := httptest.NewRequest(test.method, "http://localhost:9000"+test.path, strings.NewReader(test.body))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != test.want {
			t.Fatalf("%s %s status=%d want=%d body=%s", test.method, test.path, response.Code, test.want, response.Body.String())
		}
	}

	publicRequest := httptest.NewRequest(http.MethodGet,
		"https://minideploy.reactorlab.dev/internal/miniai/deployments/route-app/rollback-plan", nil)
	publicResponse := httptest.NewRecorder()
	publicRoutes(stubAccessValidator{}).ServeHTTP(publicResponse, publicRequest)
	if publicResponse.Code != http.StatusNotFound {
		t.Fatalf("public internal route status=%d", publicResponse.Code)
	}
}

func TestRollbackContractSerializationAndDiagnosticsNeverLeakPrivateData(t *testing.T) {
	arguments := []string{
		"DATABASE_URL=postgres://private",
		"repository credential token-secret",
		"/var/lib/minideploy/private-path",
		"raw docker output",
	}
	current := rollbackIdentityRecord("safe-contract", "a", time.Now().UTC())
	previous := rollbackIdentityRecord(current.App, "b", current.ActivatedAt.Add(-time.Hour))
	currentIdentity, err := deploymentIdentity(current)
	if err != nil {
		t.Fatal(err)
	}
	previousIdentity, err := deploymentIdentity(previous)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(miniAIRollbackResponse{
		Status: rollbackContractStatusSucceeded, App: current.App,
		AuthorizedPrevious: previousIdentity, Active: currentIdentity,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range arguments {
		if strings.Contains(string(payload), private) {
			t.Fatalf("serialized response leaked %q", private)
		}
	}

	var logs bytes.Buffer
	previousWriter := log.Writer()
	previousFlags := log.Flags()
	log.SetOutput(&logs)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(previousWriter)
		log.SetFlags(previousFlags)
	})
	logRollbackContractFailure(current.App, errors.New(strings.Join(arguments, " ")))
	for _, private := range arguments {
		if strings.Contains(logs.String(), private) {
			t.Fatalf("sanitized diagnostics leaked %q: %s", private, logs.String())
		}
	}
	if !strings.Contains(logs.String(), "operation_failed") {
		t.Fatalf("missing sanitized diagnostic category: %s", logs.String())
	}
}

func installRollbackContractStores(t *testing.T) (*JSONStore, *JSONHistoryStore) {
	t.Helper()
	root := t.TempDir()
	metadata := NewJSONStore(filepath.Join(root, "deployments.json"))
	history := NewJSONHistoryStore(filepath.Join(root, "history.json"), 3)
	previousStore, previousHistory := store, historyStore
	store, historyStore = metadata, history
	t.Cleanup(func() {
		store, historyStore = previousStore, previousHistory
	})
	return metadata, history
}

func rollbackIdentityRecord(app string, marker string, activatedAt time.Time) DeploymentRecord {
	commitCharacter := marker[0]
	if !strings.ContainsRune("abcdef0123456789", rune(commitCharacter)) {
		commitCharacter = 'a'
	}
	imageCharacter := commitCharacter
	return normalizeDeploymentRecord(DeploymentRecord{
		App:           app,
		RepoURL:       "https://github.com/example/" + app + ".git",
		Container:     "minideploy-" + app,
		Image:         "minideploy-" + app + ":" + marker,
		ImageID:       "sha256:" + strings.Repeat(string(imageCharacter), 64),
		Port:          8100,
		ContainerPort: 3000,
		HealthPath:    "/health",
		Strategy:      deploymentStrategyNodeExpress,
		Source: &DeploymentSourceRecord{
			Provider: "github", Repository: "example/" + app,
			Branch: "main", CommitSHA: strings.Repeat(string(commitCharacter), 40),
		},
		ActivatedAt: &activatedAt,
	})
}

func simulatedRollbackOperation(
	t *testing.T,
	metadata *JSONStore,
	history *JSONHistoryStore,
	calls *atomic.Int64,
) rollbackLockedOperation {
	t.Helper()
	return func(current DeploymentRecord, versions []DeploymentVersion) (DeploymentRecord, error) {
		calls.Add(1)
		previous := versions[0].RecordWithFallback(current)
		activation := time.Now().UTC().Add(time.Second)
		previous.ActivatedAt = &activation
		previous.DatabaseAttachments = cloneDatabaseAttachments(current.DatabaseAttachments)
		if err := metadata.Save(previous); err != nil {
			return DeploymentRecord{}, err
		}
		if _, err := history.Set(current.App, []DeploymentVersion{deploymentVersion(current)}); err != nil {
			return DeploymentRecord{}, err
		}
		return previous, nil
	}
}
