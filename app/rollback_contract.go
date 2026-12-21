package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	deploymentIdentityVersion        = "deployment_identity_v1"
	miniAIRollbackRequestMaxBytes    = 4 << 10
	rollbackContractStatusSucceeded  = "succeeded"
	rollbackContractStatusRejected   = "rejected"
	rollbackContractPrecondition     = "precondition_changed"
	rollbackContractNoHistory        = "no_rollback_available"
	rollbackContractIdentityMissing  = "identity_unavailable"
	rollbackContractDatabaseDetached = "database_detached"
	rollbackContractTargetMissing    = "target_not_found"
)

var (
	errDeploymentIdentityUnavailable = errors.New("deployment identity unavailable")
	errRollbackPreconditionChanged   = errors.New("rollback precondition changed")
	errRollbackResultMismatch        = errors.New("rollback result identity mismatch")
	miniAIApplicationIDPattern       = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	deploymentFingerprintPattern     = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

type deploymentReleaseIdentity struct {
	Version     string    `json:"identityVersion"`
	Fingerprint string    `json:"fingerprint"`
	CommitSHA   string    `json:"commitSha"`
	ActivatedAt time.Time `json:"activatedAt"`
}

type miniAIRollbackPlanResponse struct {
	App      string                    `json:"app"`
	Current  deploymentReleaseIdentity `json:"current"`
	Previous deploymentReleaseIdentity `json:"previous"`
}

type miniAIDeploymentIdentityResponse struct {
	App     string                    `json:"app"`
	Current deploymentReleaseIdentity `json:"current"`
}

type miniAIRollbackRequest struct {
	ExpectedCurrentFingerprint  string `json:"expectedCurrentFingerprint"`
	ExpectedPreviousFingerprint string `json:"expectedPreviousFingerprint"`
}

type miniAIRollbackResponse struct {
	Status             string                    `json:"status"`
	App                string                    `json:"app"`
	AuthorizedPrevious deploymentReleaseIdentity `json:"authorizedPrevious"`
	Active             deploymentReleaseIdentity `json:"active"`
}

type miniAIRollbackErrorResponse struct {
	Status   string `json:"status"`
	Category string `json:"category"`
}

type canonicalDeploymentImageIdentity struct {
	Name    string `json:"name"`
	ImageID string `json:"imageId"`
}

type canonicalDeploymentIdentity struct {
	Version     string                             `json:"version"`
	App         string                             `json:"app"`
	Strategy    string                             `json:"strategy"`
	CommitSHA   string                             `json:"commitSha"`
	ActivatedAt string                             `json:"activatedAt"`
	Images      []canonicalDeploymentImageIdentity `json:"images"`
}

type rollbackPlanState struct {
	Response miniAIRollbackPlanResponse
	Current  DeploymentRecord
	Versions []DeploymentVersion
}

type rollbackLockedOperation func(
	DeploymentRecord,
	[]DeploymentVersion,
) (DeploymentRecord, error)

func deploymentIdentity(record DeploymentRecord) (deploymentReleaseIdentity, error) {
	canonical, err := canonicalDeploymentIdentityFor(record)
	if err != nil {
		return deploymentReleaseIdentity{}, err
	}
	payload, err := json.Marshal(canonical)
	if err != nil {
		return deploymentReleaseIdentity{}, errDeploymentIdentityUnavailable
	}
	digest := sha256.Sum256(payload)
	return deploymentReleaseIdentity{
		Version:     deploymentIdentityVersion,
		Fingerprint: "sha256:" + hex.EncodeToString(digest[:]),
		CommitSHA:   canonical.CommitSHA,
		ActivatedAt: record.ActivatedAt.UTC(),
	}, nil
}

func canonicalDeploymentIdentityFor(record DeploymentRecord) (canonicalDeploymentIdentity, error) {
	if strings.TrimSpace(record.Strategy) == "" {
		return canonicalDeploymentIdentity{}, errDeploymentIdentityUnavailable
	}
	record = normalizeDeploymentRecord(record)
	if !miniAIApplicationIDPattern.MatchString(record.App) || record.Source == nil ||
		!gitObjectIDPattern.MatchString(record.Source.CommitSHA) ||
		record.ActivatedAt == nil || record.ActivatedAt.IsZero() {

		return canonicalDeploymentIdentity{}, errDeploymentIdentityUnavailable
	}
	switch record.Strategy {
	case deploymentStrategyDockerfile,
		deploymentStrategyFullstackViteNode,
		deploymentStrategyViteStatic,
		deploymentStrategyNodeExpress:
	default:
		return canonicalDeploymentIdentity{}, errDeploymentIdentityUnavailable
	}

	commitSHA := strings.ToLower(record.Source.CommitSHA)
	images := make([]canonicalDeploymentImageIdentity, 0, 2)
	if record.Strategy == deploymentStrategyFullstackViteNode {
		if err := validateFullstackServiceMetadata(record.Services); err != nil {
			return canonicalDeploymentIdentity{}, errDeploymentIdentityUnavailable
		}
		for _, service := range record.Services {
			imageID := strings.ToLower(service.ImageID)
			if !dockerImageIDPattern.MatchString(imageID) {
				return canonicalDeploymentIdentity{}, errDeploymentIdentityUnavailable
			}
			images = append(images, canonicalDeploymentImageIdentity{
				Name: service.Name, ImageID: imageID,
			})
		}
		sort.Slice(images, func(left, right int) bool {
			return images[left].Name < images[right].Name
		})
	} else {
		imageID := strings.ToLower(record.ImageID)
		if !dockerImageIDPattern.MatchString(imageID) {
			return canonicalDeploymentIdentity{}, errDeploymentIdentityUnavailable
		}
		images = append(images, canonicalDeploymentImageIdentity{
			Name: "application", ImageID: imageID,
		})
	}

	activatedAt := record.ActivatedAt.UTC()
	return canonicalDeploymentIdentity{
		Version: deploymentIdentityVersion, App: record.App,
		Strategy: record.Strategy, CommitSHA: commitSHA,
		ActivatedAt: activatedAt.Format(time.RFC3339Nano), Images: images,
	}, nil
}

func sameDeploymentArtifact(left, right DeploymentRecord) bool {
	leftIdentity, leftErr := canonicalDeploymentIdentityFor(left)
	rightIdentity, rightErr := canonicalDeploymentIdentityFor(right)
	if leftErr != nil || rightErr != nil {
		return false
	}
	leftIdentity.ActivatedAt = ""
	rightIdentity.ActivatedAt = ""
	leftJSON, leftErr := json.Marshal(leftIdentity)
	rightJSON, rightErr := json.Marshal(rightIdentity)
	return leftErr == nil && rightErr == nil && string(leftJSON) == string(rightJSON)
}

func currentDeploymentIdentity(app string) (miniAIDeploymentIdentityResponse, error) {
	deployMu.Lock()
	defer deployMu.Unlock()
	if !miniAIApplicationIDPattern.MatchString(app) {
		return miniAIDeploymentIdentityResponse{}, ErrDeploymentNotFound
	}
	current, err := getDeployment(app)
	if err != nil {
		return miniAIDeploymentIdentityResponse{}, err
	}
	identity, err := deploymentIdentity(current)
	if err != nil {
		return miniAIDeploymentIdentityResponse{}, errDeploymentIdentityUnavailable
	}
	return miniAIDeploymentIdentityResponse{App: app, Current: identity}, nil
}

func rollbackPlan(app string) (miniAIRollbackPlanResponse, error) {
	deployMu.Lock()
	defer deployMu.Unlock()
	state, err := rollbackPlanLocked(app)
	return state.Response, err
}

func rollbackPlanLocked(app string) (rollbackPlanState, error) {
	if !miniAIApplicationIDPattern.MatchString(app) {
		return rollbackPlanState{}, ErrDeploymentNotFound
	}
	current, err := getDeployment(app)
	if err != nil {
		return rollbackPlanState{}, err
	}
	if current.DatabaseDetached {
		return rollbackPlanState{}, ErrDatabaseDetached
	}
	versions, err := historyStore.List(app)
	if err != nil {
		return rollbackPlanState{}, fmt.Errorf("load deployment history: %w", err)
	}
	if len(versions) == 0 {
		return rollbackPlanState{}, ErrNoRollbackVersion
	}
	// MiniAI authorization never derives identity from compatibility fallback.
	// The ordinary rollback implementation may still inherit non-identity runtime
	// configuration, but every identity field must exist in the history record.
	if strings.TrimSpace(versions[0].Strategy) == "" {
		return rollbackPlanState{}, errDeploymentIdentityUnavailable
	}
	previous := versions[0].RecordWithFallback(current)
	if previous.App != current.App {
		return rollbackPlanState{}, errDeploymentIdentityUnavailable
	}
	currentIdentity, err := deploymentIdentity(current)
	if err != nil {
		return rollbackPlanState{}, errDeploymentIdentityUnavailable
	}
	previousIdentity, err := deploymentIdentity(versions[0].Record())
	if err != nil || previousIdentity.Fingerprint == currentIdentity.Fingerprint {
		return rollbackPlanState{}, errDeploymentIdentityUnavailable
	}
	return rollbackPlanState{
		Response: miniAIRollbackPlanResponse{
			App: app, Current: currentIdentity, Previous: previousIdentity,
		},
		Current:  current,
		Versions: append([]DeploymentVersion(nil), versions...),
	}, nil
}

func rollbackDeploymentPreconditioned(
	app string,
	expectedCurrent string,
	expectedPrevious string,
) (DeploymentRecord, deploymentReleaseIdentity, error) {
	return rollbackDeploymentPreconditionedWithOperation(
		app, expectedCurrent, expectedPrevious, rollbackDeploymentLocked,
	)
}

func rollbackDeploymentPreconditionedWithOperation(
	app string,
	expectedCurrent string,
	expectedPrevious string,
	operation rollbackLockedOperation,
) (DeploymentRecord, deploymentReleaseIdentity, error) {
	if operation == nil || !deploymentFingerprintPattern.MatchString(expectedCurrent) ||
		!deploymentFingerprintPattern.MatchString(expectedPrevious) ||
		expectedCurrent == expectedPrevious {

		return DeploymentRecord{}, deploymentReleaseIdentity{}, errRollbackPreconditionChanged
	}
	deployMu.Lock()
	defer deployMu.Unlock()

	state, err := rollbackPlanLocked(app)
	if err != nil {
		if errors.Is(err, ErrDeploymentNotFound) || errors.Is(err, ErrNoRollbackVersion) ||
			errors.Is(err, ErrDatabaseDetached) || errors.Is(err, errDeploymentIdentityUnavailable) {

			return DeploymentRecord{}, deploymentReleaseIdentity{}, errRollbackPreconditionChanged
		}
		return DeploymentRecord{}, deploymentReleaseIdentity{}, err
	}
	if state.Response.Current.Fingerprint != expectedCurrent ||
		state.Response.Previous.Fingerprint != expectedPrevious {

		return DeploymentRecord{}, deploymentReleaseIdentity{}, errRollbackPreconditionChanged
	}
	authorizedPrevious := state.Versions[0].RecordWithFallback(state.Current)
	record, err := operation(state.Current, state.Versions)
	if err != nil {
		return DeploymentRecord{}, deploymentReleaseIdentity{}, err
	}
	if !sameDeploymentArtifact(record, authorizedPrevious) {
		return record, state.Response.Previous, errRollbackResultMismatch
	}
	authoritative, err := getDeployment(app)
	if err != nil || !sameDeploymentArtifact(authoritative, authorizedPrevious) {
		return record, state.Response.Previous, errRollbackResultMismatch
	}
	return authoritative, state.Response.Previous, nil
}

func miniAIDeploymentIdentityHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	app := r.PathValue("app")
	if !validMiniAIRollbackPath(r, app, "/identity") {
		http.Error(w, "invalid deployment identity request", http.StatusBadRequest)
		return
	}
	identity, err := currentDeploymentIdentity(app)
	if errors.Is(err, ErrDeploymentNotFound) {
		writeJSON(w, http.StatusNotFound, miniAIRollbackErrorResponse{
			Status: rollbackContractStatusRejected, Category: rollbackContractTargetMissing,
		})
		return
	}
	if errors.Is(err, errDeploymentIdentityUnavailable) {
		writeJSON(w, http.StatusConflict, miniAIRollbackErrorResponse{
			Status: rollbackContractStatusRejected, Category: rollbackContractIdentityMissing,
		})
		return
	}
	if err != nil {
		http.Error(w, "deployment identity unavailable", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, identity)
}

func miniAIRollbackPlanHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	app := r.PathValue("app")
	if !validMiniAIRollbackPath(r, app, "/rollback-plan") {
		http.Error(w, "invalid rollback plan request", http.StatusBadRequest)
		return
	}
	plan, err := rollbackPlan(app)
	if err != nil {
		writeMiniAIRollbackPlanError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

func miniAIRollbackDeploymentHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	app := r.PathValue("app")
	if !validMiniAIRollbackPath(r, app, "/rollback") {
		http.Error(w, "invalid rollback request", http.StatusBadRequest)
		return
	}
	var request miniAIRollbackRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, miniAIRollbackRequestMaxBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || requireMiniAIJSONEOF(decoder) != nil {
		http.Error(w, "invalid rollback request", http.StatusBadRequest)
		return
	}

	record, authorizedPrevious, err := rollbackDeploymentPreconditioned(
		app,
		request.ExpectedCurrentFingerprint,
		request.ExpectedPreviousFingerprint,
	)
	if errors.Is(err, errRollbackPreconditionChanged) {
		writeJSON(w, http.StatusConflict, miniAIRollbackErrorResponse{
			Status: rollbackContractStatusRejected, Category: rollbackContractPrecondition,
		})
		return
	}
	if err != nil {
		logRollbackContractFailure(app, err)
		http.Error(w, "rollback failed; final result is unavailable", http.StatusInternalServerError)
		return
	}
	active, err := deploymentIdentity(record)
	if err != nil {
		logRollbackContractFailure(app, err)
		http.Error(w, "rollback result could not be validated", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, miniAIRollbackResponse{
		Status:             rollbackContractStatusSucceeded,
		App:                app,
		AuthorizedPrevious: authorizedPrevious,
		Active:             active,
	})
}

func validMiniAIRollbackPath(r *http.Request, app string, suffix string) bool {
	if r == nil || !miniAIApplicationIDPattern.MatchString(app) || r.URL.RawQuery != "" ||
		r.URL.ForceQuery || r.URL.Path != "/internal/miniai/deployments/"+app+suffix ||
		r.URL.EscapedPath() != "/internal/miniai/deployments/"+url.PathEscape(app)+suffix {

		return false
	}
	return true
}

func requireMiniAIJSONEOF(decoder *json.Decoder) error {
	var extra any
	err := decoder.Decode(&extra)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		return errors.New("multiple JSON values")
	}
	return err
}

func writeMiniAIRollbackPlanError(w http.ResponseWriter, err error) {
	category := ""
	status := http.StatusConflict
	switch {
	case errors.Is(err, ErrDeploymentNotFound):
		category, status = rollbackContractTargetMissing, http.StatusNotFound
	case errors.Is(err, ErrNoRollbackVersion):
		category = rollbackContractNoHistory
	case errors.Is(err, ErrDatabaseDetached):
		category = rollbackContractDatabaseDetached
	case errors.Is(err, errDeploymentIdentityUnavailable):
		category = rollbackContractIdentityMissing
	default:
		http.Error(w, "rollback plan unavailable", http.StatusInternalServerError)
		return
	}
	writeJSON(w, status, miniAIRollbackErrorResponse{
		Status: rollbackContractStatusRejected, Category: category,
	})
}

func logRollbackContractFailure(app string, err error) {
	// Do not log the wrapped Docker, migration, filesystem, or upstream error:
	// those errors may contain private runtime data. The closed operation label is
	// sufficient for sanitized diagnostics at this boundary.
	if app != "" && err != nil {
		log.Printf("preconditioned rollback failed for %s: operation_failed", app)
	}
}
