package core

// CIOptimizerCoverage records which analyzers had sufficient evidence for one
// execution. Old executions and uncovered analyzers are represented by zero bits.
type CIOptimizerCoverage uint8

const (
	CIOptimizerGo CIOptimizerCoverage = 1 << iota
	CIOptimizerNx
	CIOptimizerDocker
	CIOptimizerArtifact
	CIOptimizerClassification
)
