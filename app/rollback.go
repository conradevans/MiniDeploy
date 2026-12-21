package main

import (
	"errors"
	"fmt"
	"log"
	"time"
)

var ErrNoRollbackVersion = errors.New(
	"no rollback version available",
)

func restorePreviousContainer(
	record DeploymentRecord,
	shouldRun bool,
) error {
	record = normalizeDeploymentRecord(record)

	if record.Image == "" {
		return fmt.Errorf(
			"previous image is unknown",
		)
	}

	environment, err := runtimeEnvironmentStore.Load(
		record.App,
	)
	if err != nil {
		return fmt.Errorf(
			"load current runtime environment: %w",
			err,
		)
	}

	if err := verifyRuntimeEnvironmentMetadata(
		record,
		environment,
	); err != nil {
		return fmt.Errorf(
			"verify current runtime environment: %w",
			err,
		)
	}

	if err := startManagedDeploymentContainer(
		record.App,
		record.Container,
		record.Image,
		record.Port,
		record.ContainerPort,
		record.Strategy,
		environment,
	); err != nil {
		return err
	}

	if !shouldRun {
		if output, err := runCommand(
			"",
			"docker",
			"stop",
			record.Container,
		); err != nil {
			log.Printf(
				"failed to restore stopped state:\n%s",
				output,
			)
			return err
		}
	}

	return nil
}

func rollbackDeployment(
	current DeploymentRecord,
) (DeploymentRecord, error) {
	deployMu.Lock()
	defer deployMu.Unlock()

	current = normalizeDeploymentRecord(current)
	versions, err := historyStore.List(current.App)
	if err != nil {
		return DeploymentRecord{}, fmt.Errorf(
			"load deployment history: %w",
			err,
		)
	}
	return rollbackDeploymentLocked(current, versions)
}

func rollbackCurrentDeployment(app string) (DeploymentRecord, error) {
	deployMu.Lock()
	defer deployMu.Unlock()

	if !miniAIApplicationIDPattern.MatchString(app) {
		return DeploymentRecord{}, ErrDeploymentNotFound
	}
	current, err := getDeployment(app)
	if err != nil {
		return DeploymentRecord{}, err
	}
	versions, err := historyStore.List(app)
	if err != nil {
		return DeploymentRecord{}, fmt.Errorf("load deployment history: %w", err)
	}
	return rollbackDeploymentLocked(current, versions)
}

func rollbackDeploymentLocked(
	current DeploymentRecord,
	versions []DeploymentVersion,
) (DeploymentRecord, error) {
	current = normalizeDeploymentRecord(current)

	if current.DatabaseDetached {
		return DeploymentRecord{}, ErrDatabaseDetached
	}

	if current.Strategy == deploymentStrategyFullstackViteNode {
		return rollbackFullstackLocked(current, versions)
	}

	environment, err := runtimeEnvironmentStore.Load(
		current.App,
	)
	if err != nil {
		return DeploymentRecord{}, fmt.Errorf(
			"load current runtime environment: %w",
			err,
		)
	}

	if err := verifyRuntimeEnvironmentMetadata(
		current,
		environment,
	); err != nil {
		return DeploymentRecord{}, err
	}

	resetDeploymentLog(current.App, "zero-downtime rollback")
	deploymentEvent(
		current.App,
		"Current version remains live on port %d.",
		current.Port,
	)

	if len(versions) == 0 {
		return DeploymentRecord{}, ErrNoRollbackVersion
	}

	previous := versions[0]
	previousRecord := previous.RecordWithFallback(current)
	previousRecord.DatabaseAttachments = cloneDatabaseAttachments(current.DatabaseAttachments)
	previousRecord.GuestVisible = current.GuestVisible

	deploymentEvent(
		current.App,
		"Selected rollback image: %s",
		previousRecord.Image,
	)

	if _, err := runCommand(
		"",
		"docker",
		"image",
		"inspect",
		previousRecord.Image,
	); err != nil {
		return DeploymentRecord{}, fmt.Errorf(
			"previous Docker image is unavailable: %w",
			err,
		)
	}
	runtime, err := resolveDatabaseRuntime(previousRecord, environment)
	if err != nil {
		return DeploymentRecord{}, err
	}
	if err := runReactorLabMigration(
		current.App, previousRecord.Image, previousRecord.PackageManager,
		previousRecord.ReactorLabMigration, runtime,
	); err != nil {
		return DeploymentRecord{}, err
	}

	versionID := fmt.Sprintf(
		"%d",
		time.Now().UnixNano(),
	)

	candidateName := fmt.Sprintf(
		"minideploy-%s-rollback-%s",
		current.App,
		versionID,
	)

	candidatePort, err := findAvailablePort(
		minDeployPort,
		maxDeployPort,
	)
	if err != nil {
		return DeploymentRecord{}, fmt.Errorf(
			"allocate rollback candidate port: %w",
			err,
		)
	}

	log.Printf(
		"Starting zero-downtime rollback candidate for %s while current version stays live",
		current.App,
	)

	deploymentEvent(
		current.App,
		"Starting rollback candidate on port %d...",
		candidatePort,
	)

	if len(environment) > 0 ||
		previousRecord.Strategy == deploymentStrategyNodeExpress {

		deploymentEvent(
			current.App,
			"Applying current runtime environment to rollback candidate securely...",
		)
	}

	if err := startManagedDeploymentContainerWithOptions(
		current.App,
		candidateName,
		previousRecord.Image,
		candidatePort,
		previousRecord.ContainerPort,
		previousRecord.Strategy,
		runtime.Environment,
		managedContainerOptions{DataNetwork: runtime.DataNetwork},
	); err != nil {
		return DeploymentRecord{}, fmt.Errorf(
			"start rollback candidate: %w",
			err,
		)
	}

	cleanupCandidate := func() {
		_, _ = runCommand(
			"",
			"docker",
			"rm",
			"-f",
			candidateName,
		)
	}

	if err := verifyContainerStartup(
		candidateName,
	); err != nil {
		logs, _ := containerLogs(
			candidateName,
			100,
			runtime.Redaction,
		)

		cleanupCandidate()

		return DeploymentRecord{}, fmt.Errorf(
			"rollback candidate failed startup verification: %w; logs: %s",
			err,
			logs,
		)
	}

	if err := verifyHTTPHealthPath(
		candidatePort,
		previousRecord.HealthPath,
	); err != nil {
		logs, _ := containerLogs(
			candidateName,
			100,
			runtime.Redaction,
		)

		cleanupCandidate()

		return DeploymentRecord{}, fmt.Errorf(
			"rollback candidate failed HTTP verification: %w; logs: %s",
			err,
			logs,
		)
	}

	log.Printf(
		"Rollback candidate for %s is healthy on port %d; current version remains live on port %d",
		current.App,
		candidatePort,
		current.Port,
	)

	deploymentEvent(
		current.App,
		"Rollback candidate passed startup and HTTP health checks.",
	)

	newRecord := rollbackCandidateRecord(
		previousRecord,
		candidateName,
		candidatePort,
		environment,
	)

	// Make the healthy rollback candidate the desired active deployment.
	// The current container is deliberately still running.
	if err := store.Save(newRecord); err != nil {
		cleanupCandidate()

		return DeploymentRecord{}, fmt.Errorf(
			"save rollback candidate metadata: %w",
			err,
		)
	}

	// Atomically switch Caddy to the healthy rollback candidate.
	if err := syncProxyRoutes(); err != nil {
		log.Printf(
			"rollback proxy cutover failed for %s; restoring current route: %v",
			current.App,
			err,
		)

		if restoreErr := store.Save(current); restoreErr != nil {
			log.Printf(
				"failed restoring current metadata for %s: %v",
				current.App,
				restoreErr,
			)
		} else if restoreErr := syncProxyRoutes(); restoreErr != nil {
			log.Printf(
				"failed restoring current proxy route for %s: %v",
				current.App,
				restoreErr,
			)
		}

		cleanupCandidate()

		return DeploymentRecord{}, fmt.Errorf(
			"switch proxy to rollback candidate: %w",
			err,
		)
	}

	deploymentEvent(
		current.App,
		"Caddy switched traffic from port %d to rollback port %d.",
		current.Port,
		candidatePort,
	)

	log.Printf(
		"Caddy cut over rollback of %s from port %d to healthy candidate port %d",
		current.App,
		current.Port,
		candidatePort,
	)

	// Put the version we just left at the front of history.
	// This also means another rollback can move back to it.
	updatedHistory := append(
		[]DeploymentVersion{
			deploymentVersion(current),
		},
		versions[1:]...,
	)

	pruned, historyErr := historyStore.Set(
		current.App,
		updatedHistory,
	)

	if historyErr != nil {
		log.Printf(
			"warning: rollback succeeded but history update failed for %s: %v",
			current.App,
			historyErr,
		)
	} else {
		removePrunedHistoryImages(
			pruned,
			newRecord.Image,
		)
	}

	// New traffic is already reaching the rollback candidate,
	// so it is now safe to retire the formerly active container.
	if current.Container != "" &&
		current.Container != candidateName &&
		containerExists(current.Container) {

		if output, err := runCommand(
			"",
			"docker",
			"rm",
			"-f",
			current.Container,
		); err != nil {
			log.Printf(
				"warning: rollback is live, but old container %s could not be removed: %v\n%s",
				current.Container,
				err,
				output,
			)
		} else {
			log.Printf(
				"Retired pre-rollback container %s after successful proxy cutover",
				current.Container,
			)
		}
	}

	log.Printf(
		"Zero-downtime rollback of %s completed: port %d -> %d, image %s",
		current.App,
		current.Port,
		candidatePort,
		previousRecord.Image,
	)

	deploymentEvent(
		current.App,
		"Zero-downtime rollback completed successfully.",
	)

	return newRecord, nil
}

func rollbackCandidateRecord(
	previous DeploymentRecord,
	container string,
	port int,
	environment map[string]string,
) DeploymentRecord {
	record := previous
	record.Container = container
	record.Port = port
	record.EnvironmentVariables = runtimeEnvironmentNames(
		environment,
	)
	record = activateDeploymentRecord(record)

	return record
}

func removePrunedHistoryImages(
	versions []DeploymentVersion,
	keepImages ...string,
) {
	keep := make(map[string]bool)

	for _, image := range keepImages {
		keep[image] = true
	}

	for _, version := range versions {
		record := version.Record()
		if record.Strategy == deploymentStrategyFullstackViteNode {
			if err := validateFullstackServiceMetadata(record.Services); err != nil {
				log.Printf("warning: refusing to prune invalid full-stack history: %v", err)
				continue
			}
			for _, service := range record.Services {
				if keep[service.Image] {
					continue
				}
				if err := removeFullstackImage(
					record.App,
					service.Name,
					service.Image,
				); err != nil {
					log.Printf(
						"warning: failed to prune old %s image %s: %v",
						service.Name,
						service.Image,
						err,
					)
				}
			}
			continue
		}

		if version.Image == "" || keep[version.Image] {
			continue
		}
		if output, err := runCommand(
			"",
			"docker",
			"image",
			"rm",
			version.Image,
		); err != nil {
			log.Printf(
				"warning: failed to prune old image %s:\n%s",
				version.Image,
				output,
			)
		}
	}
}
