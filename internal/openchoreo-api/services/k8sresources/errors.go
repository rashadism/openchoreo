// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package k8sresources

import "errors"

var (
	ErrReleaseBindingNotFound = errors.New("release binding not found")
	// ErrEndpointReleaseBindingNotFound means the endpoint release binding does not exist.
	ErrEndpointReleaseBindingNotFound = errors.New("endpoint release binding not found")
	ErrProjectReleaseBindingNotFound  = errors.New("project release binding not found")
	ErrRenderedReleaseNotFound        = errors.New("rendered release not found")
	ErrComponentReleaseNotFound       = errors.New("component release not found")
	ErrEnvironmentNotFound            = errors.New("environment not found")
	ErrResourceNotFound               = errors.New("resource not found in rendered release")
	// ErrResourceTreeIncomplete means the live tree walk that would prove or
	// disprove membership did not complete (an agent/gateway error, a forbidden
	// edge, or truncation), so absence of the target is not authoritative. It must
	// surface as a retryable server error, never as a 404 that reads as "the
	// resource does not exist".
	ErrResourceTreeIncomplete = errors.New("resource tree discovery was incomplete")
	// ErrResourceMatchAmbiguous means the requested identity matched more than one
	// live tree member, so choosing one would be an arbitrary guess.
	ErrResourceMatchAmbiguous    = errors.New("resource identity matched more than one live tree member")
	ErrInvalidContainer          = errors.New("container not found in pod")
	ErrNotCronJobWorkload        = errors.New("release binding component is not a cronjob workload")
	ErrCronJobNotFound           = errors.New("cronjob not found in rendered release")
	ErrTriggerConflict           = errors.New("a job with the same name already exists, retry the trigger")
	ErrTriggerContainerAmbiguous = errors.New("cannot determine which container to apply args to")

	ErrNotAteWorkload      = errors.New("release binding component is not an ate workload")
	ErrAteTemplateNotFound = errors.New("the component's AteTemplate was not found in the data plane")
	// ErrAteTemplateAmbiguous means the release names more than one AteTemplate, or one outside its namespace.
	ErrAteTemplateAmbiguous = errors.New("the component's rendered release does not name exactly one AteTemplate in its own namespace")
	ErrAteSessionNotFound   = errors.New("session not found")
	// ErrAteNotInstalled means the data plane's cluster agent has no route to ateor-gateway.
	ErrAteNotInstalled = errors.New("Agent Substrate support is not installed in the data plane")
	ErrAteInvalidQuery = errors.New("invalid session query")
	// ErrAteTimeout means no answer in time. A suspend, wake or delete may still complete.
	ErrAteTimeout = errors.New("the data plane did not answer in time")
)

// AteSessionConflictError means the session cannot take the operation right now.
type AteSessionConflictError struct {
	Message string
}

func (e *AteSessionConflictError) Error() string { return e.Message }

// AteBusyError means the data plane cannot take the call right now and the caller should try again.
type AteBusyError struct {
	// RetryAfter is how many seconds the data plane asks the caller to wait.
	RetryAfter int
	// Message is the data plane's reason, when it gave one.
	Message string
}

func (e *AteBusyError) Error() string { return "the data plane is busy" }
