package audit_test

import (
	"testing"

	"github.com/zoumo/mass/superagent/integration/testsupport/recordingtest"
)

func TestRecordingGate(t *testing.T) {
	recordingtest.RunGate(t)
}

func TestRecordingAuditRejectsInvalidCaseSelection(t *testing.T) {
	recordingtest.RunAuditRejectsInvalidCaseSelection(t)
}

func TestRecordingAuditRejectsInvalidRegistry(t *testing.T) {
	recordingtest.RunAuditRejectsInvalidRegistry(t)
}

func TestRecordingAuditRejectsInvalidArtifacts(t *testing.T) {
	recordingtest.RunAuditRejectsInvalidArtifacts(t)
}

func TestRecordingAuditRejectsSensitiveMaterial(t *testing.T) {
	recordingtest.RunAuditRejectsSensitiveMaterial(t)
}

func TestRecordingRejectsIncompleteExecution(t *testing.T) {
	recordingtest.RunRejectsIncompleteExecution(t)
}

func TestRecordingRejectsInvalidMaterial(t *testing.T) {
	recordingtest.RunRejectsInvalidMaterial(t)
}
