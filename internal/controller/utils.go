/*
RabbitMQ Messaging Topology Kubernetes Operator
Copyright 2021 VMware, Inc.

This product is licensed to you under the Mozilla Public License 2.0 license (the "License").  You may not use this product except in compliance with the Mozilla 2.0 License.

This product may include a number of subcomponents with separate copyright notices and license terms. Your use of these subcomponents is subject to the terms and conditions of the subcomponent's license, as noted in the LICENSE file.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	rabbithole "github.com/michaelklishin/rabbit-hole/v3"
	topology "github.com/rabbitmq/messaging-topology-operator/api/v1beta1"
	"github.com/rabbitmq/messaging-topology-operator/rabbitmqclient"
	"k8s.io/client-go/tools/events"
	clientretry "k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1 "k8s.io/api/core/v1"
)

// returned in some cases as an error when rabbithole encounters a 404 response
var rabbithole404 = rabbithole.ErrorResponse{
	StatusCode: 404,
	Message:    "Object Not Found",
	Reason:     "Not Found",
}

// TODO: check possible status code response from RabbitMQ
// validate status code above 300 might not be all failure case
func validateResponse(res *http.Response, err error) error {
	if err != nil {
		return err
	}
	if res == nil {
		return errors.New("failed to validate empty HTTP response")
	}

	if res.StatusCode >= http.StatusMultipleChoices {
		body, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		return &rabbitmqAPIError{statusCode: res.StatusCode, body: body}
	}
	return nil
}

type rabbitmqAPIError struct {
	statusCode int
	body       []byte
}

func (e *rabbitmqAPIError) Error() string {
	return fmt.Sprintf("RabbitMQ management API request failed with status code %d", e.statusCode)
}

// ErrNotFound is a custom error
// used in all controllers when deleting objects from rabbitmq server and status code is 404
var ErrNotFound = errors.New("not found")

func validateResponseForDeletion(res *http.Response, err error) error {
	if res != nil && res.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	return validateResponse(res, err)
}

func addFinalizerIfNeeded(ctx context.Context, k8sClient client.Client, obj client.Object) error {
	finalizer := deletionFinalizer(obj.GetObjectKind().GroupVersionKind().Kind)
	if obj.GetDeletionTimestamp().IsZero() && !controllerutil.ContainsFinalizer(obj, finalizer) {
		controllerutil.AddFinalizer(obj, finalizer)
		if err := k8sClient.Update(ctx, obj); err != nil {
			return fmt.Errorf("failed to add deletionFinalizer: %w", err)
		}
	}
	return nil
}

func removeFinalizer(ctx context.Context, k8sClient client.Client, obj client.Object) error {
	finalizer := deletionFinalizer(obj.GetObjectKind().GroupVersionKind().Kind)
	controllerutil.RemoveFinalizer(obj, finalizer)
	if err := k8sClient.Update(ctx, obj); err != nil {
		return fmt.Errorf("failed to delete finalizer: %w", err)
	}
	return nil
}

// deletionFinalizer returns generated deletion finalizer
// finalizers follow the format of deletion.finalizers.kind-plural-form.rabbitmq.com
// for example: deletion.finalizers.bindings.rabbitmq.com and deletion.finalizers.policies.rabbitmq.com
func deletionFinalizer(kind string) string {
	var plural string
	switch kind {
	case "Policy":
		plural = "policies"
	case "OperatorPolicy":
		plural = "operatorpolicies"
	default:
		plural = strings.ToLower(kind) + "s"
	}
	return fmt.Sprintf("deletion.finalizers.%s.%s", plural, "rabbitmq.com")
}

// handleRMQReferenceParseError handles the error output from internal.ParseReference, returning a
// result for the Reconcile loop for a controller, and adding logs or status updates on the object being reconciled.
func handleRMQReferenceParseError(ctx context.Context, k8sClient client.Client, eventRecorder events.EventRecorder, object client.Object, objectConditions *[]topology.Condition, err error) (ctrl.Result, error) {
	logger := ctrl.LoggerFrom(ctx)
	if err == nil {
		logger.Error(errors.New("expected error to parse, but it was nil"), "Failed to parse error from RabbitmqClusterReference parsing")
		return reconcile.Result{}, err
	}
	if errors.Is(err, rabbitmqclient.ErrNoSuchRabbitmqCluster) && !object.GetDeletionTimestamp().IsZero() {
		logger.Info(noSuchRabbitDeletion, "object", object.GetName())
		eventRecorder.Eventf(
			object,
			nil,
			corev1.EventTypeNormal,
			"SuccessfulDelete",
			deleteEventAction,
			"successfully deleted %s",
			object.GetName(),
		)
		return reconcile.Result{}, removeFinalizer(ctx, k8sClient, object)
	}
	if errors.Is(err, rabbitmqclient.ErrNoSuchRabbitmqCluster) {
		// If the object is not being deleted, but the RabbitmqCluster no longer exists, it could be that
		// the Cluster is temporarily down. Requeue until it comes back up.
		logger.Info("Could not generate rabbitClient for non existent cluster: " + err.Error())
		*objectConditions = []topology.Condition{topology.NotReady(err.Error(), *objectConditions)}
		if writerErr := clientretry.RetryOnConflict(clientretry.DefaultRetry, func() error {
			return k8sClient.Status().Update(ctx, object)
		}); writerErr != nil {
			logger.Error(writerErr, failedStatusUpdate, "object", object.GetName())
		}
		return reconcile.Result{RequeueAfter: 10 * time.Second}, err
	}
	if errors.Is(err, rabbitmqclient.ErrResourceNotAllowed) {
		logger.Info("Could not create resource: " + err.Error())
		*objectConditions = []topology.Condition{
			topology.NotReady(rabbitmqclient.ErrResourceNotAllowed.Error(), *objectConditions),
		}
		if writerErr := clientretry.RetryOnConflict(clientretry.DefaultRetry, func() error {
			return k8sClient.Status().Update(ctx, object)
		}); writerErr != nil {
			logger.Error(writerErr, failedStatusUpdate, "object", object.GetName())
		}
		return reconcile.Result{}, nil
	}
	logger.Error(err, failedParseClusterRef)
	return reconcile.Result{}, err
}

// shouldSkipDeletion checks the DeletionPolicy and logs if deletion should be skipped.
func shouldSkipDeletion(ctx context.Context, deletionPolicy string, resourceName string) bool {
	logger := ctrl.LoggerFrom(ctx)
	if deletionPolicy == "retain" {
		logger.Info("Skipping deletion in RabbitMQ server due to deletionPolicy=retain", "resource", resourceName)
		return true
	}
	return false
}
