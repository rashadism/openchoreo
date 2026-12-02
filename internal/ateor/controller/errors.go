// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func isNotFound(err error) bool      { return status.Code(err) == codes.NotFound }
func isAlreadyExists(err error) bool { return status.Code(err) == codes.AlreadyExists }
func isInvalid(err error) bool       { return status.Code(err) == codes.InvalidArgument }

func isNotEmpty(err error) bool { return status.Code(err) == codes.FailedPrecondition }
