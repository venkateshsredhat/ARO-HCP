// Copyright 2025 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-logr/logr"

	"k8s.io/utils/ptr"

	"github.com/Azure/ARO-Tools/pipelines/graph"
	"github.com/Azure/ARO-Tools/pipelines/types"
	"github.com/Azure/ARO-Tools/tools/cmdutils"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeploymentstacks"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
)

// generateDeploymentStackName creates a deployment stack name based on:
// service group / resource group / step name / cloud / env / region / stamp
// This ensures the name is stable over time while being unique across deployment contexts.
// The name is always hashed using base32(sha224(inputs)) to guarantee it fits within Azure's
// 64-character deployment name limit. The resulting name is 45 characters.
// The original inputs should be stored as tags on the deployment stack for traceability.
func generateDeploymentStackName(serviceGroup, resourceGroup, stepName, cloud, environment, region, stamp string) string {
	parts := []string{
		serviceGroup,
		resourceGroup,
		stepName,
		cloud,
		environment,
		region,
		stamp,
	}
	fullName := strings.Join(parts, "-")
	hash := sha256.Sum224([]byte(fullName))
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(hash[:]))
}

// runArmStackStep transforms a .bicep + .bicepparam into an ARM deployment stack. The deployment stack name is
// generated from: service group / resource group / step name / cloud / env / region / stamp. This ensures the
// name remains stable over time (required for deployment stacks) while being unique across environments and regions.
// This logic is a transliteration of the equivalent logic in the `az` CLI:
// https://github.com/Azure/azure-cli/blob/cf11272c36d2680a65bd775e10d338afa3a8b902/src/azure-cli/azure/cli/command_modules/resource/custom.py#L1396-L1405
func runArmStackStep(
	ctx context.Context,
	options *StepRunOptions,
	executionTarget ExecutionTarget,
	id graph.Identifier,
	step *types.ARMStackStep,
	state *ExecutionState,
	environment string,
	stamp string,
) (Output, DetailsProducer, error) {
	logger := logr.FromContextOrDiscard(ctx)

	cred, err := cmdutils.GetAzureTokenCredentials()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get credentials: %w", err)
	}
	resourceGroupClient, err := armresources.NewResourceGroupsClient(executionTarget.GetSubscriptionID(), cred, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create resource group client: %w", err)
	}
	stackClient, err := armdeploymentstacks.NewClient(executionTarget.GetSubscriptionID(), cred, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create deployment stack client: %w", err)
	}
	operationsClient, err := armresources.NewDeploymentOperationsClient(executionTarget.GetSubscriptionID(), cred, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create deployment operations client: %w", err)
	}
	getOperationsClient := NewCachedOperationsClientGetter(executionTarget.GetSubscriptionID(), operationsClient, cred, nil)

	// A deployment stack always deploys resources into the group, so it reconciles tags.
	if err := ensureResourceGroupExists(ctx, resourceGroupClient, executionTarget.GetRegion(), executionTarget.GetResourceGroup(), !options.NoPersist, options.ResourceGroupTags, true); err != nil {
		return nil, nil, fmt.Errorf("failed to ensure resource group exists: %w", err)
	}

	// Generate deployment stack name using the full context
	deploymentStackName := generateDeploymentStackName(
		id.ServiceGroup,
		id.ResourceGroup,
		step.StepName(),
		options.Cloud,
		environment,
		executionTarget.GetRegion(),
		stamp,
	)

	state.RLock()
	inputValues, err := getInputValues(id.ServiceGroup, step.Variables, options.Configuration, state.GetOutputs(id.Stamp))
	state.RUnlock()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get input values: %w", err)
	}

	template, params, err := transformParameters(ctx, options.BicepClient, options.Configuration, inputValues, step.Parameters, options.PipelineDirectory, options.SkipBicepparamValidation)
	if err != nil {
		return nil, nil, err
	}

	adaptedParams := map[string]*armdeploymentstacks.DeploymentParameter{}
	for k, v := range params {
		asMap, ok := v.(map[string]any)
		if !ok {
			return nil, nil, fmt.Errorf("failed to convert parameter %s to map, got %T", k, v)
		}
		adaptedParams[k] = &armdeploymentstacks.DeploymentParameter{
			Value: asMap["value"],
		}
	}

	stack := armdeploymentstacks.DeploymentStack{
		Properties: &armdeploymentstacks.DeploymentStackProperties{
			ActionOnUnmanage: &armdeploymentstacks.ActionOnUnmanage{
				Resources:        ptr.To(armdeploymentstacks.DeploymentStacksDeleteDetachEnum(step.ActionOnUnmanage)),
				ResourceGroups:   ptr.To(armdeploymentstacks.DeploymentStacksDeleteDetachEnum(step.ActionOnUnmanage)),
				ManagementGroups: ptr.To(armdeploymentstacks.DeploymentStacksDeleteDetachEnum(step.ActionOnUnmanage)),
			},
			BypassStackOutOfSyncError: ptr.To(step.BypassStackOutOfSyncError),
			DenySettings: &armdeploymentstacks.DenySettings{
				Mode:               ptr.To(armdeploymentstacks.DenySettingsModeNone),
				ApplyToChildScopes: ptr.To(false),
				ExcludedActions:    []*string{},
				ExcludedPrincipals: []*string{},
			},
			Parameters: adaptedParams,
			Template:   template,
		},
		Tags: map[string]*string{
			"serviceGroup":  ptr.To(id.ServiceGroup),
			"resourceGroup": ptr.To(id.ResourceGroup),
			"stepName":      ptr.To(step.StepName()),
			"cloud":         ptr.To(options.Cloud),
			"environment":   ptr.To(environment),
			"region":        ptr.To(executionTarget.GetRegion()),
			"stamp":         ptr.To(stamp),
		},
	}

	inputs := stackInputs{
		Stack:           &stack,
		DeploymentLevel: step.DeploymentLevel,
		ResourceGroup:   executionTarget.GetResourceGroup(),
		StepName:        deploymentStackName,
	}

	_, skip, commit, err := checkCachedOutput[ArmOutput](logger, inputs, options.StepCacheDir)
	if err != nil {
		return nil, nil, err
	}
	if skip != nil {
		return skip, nil, nil
	}

	var output armdeploymentstacks.DeploymentStack
	switch step.DeploymentLevel {
	case "Subscription":
		stack.Location = ptr.To(executionTarget.GetRegion())
		poller, err := stackClient.BeginCreateOrUpdateAtSubscription(ctx, deploymentStackName, stack, nil)
		if err != nil {
			if isStackInProgressError(err) {
				logger.V(1).Info("Deployment stack already being updated by a concurrent run, waiting for it to complete.", "stack", deploymentStackName)
				existingOutput, waitErr := waitForExistingStackAtSubscription(ctx, stackClient, deploymentStackName)
				if waitErr != nil {
					return nil, nil, waitErr
				}
				return existingOutput, nil, commit(existingOutput)
			}
			return nil, nil, fmt.Errorf("failed to create or update deployment stack at subscription scope: %w", err)
		}
		result, err := poller.PollUntilDone(ctx, nil)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to wait for deployment stack at subscription scope: %w", err)
		}
		output = result.DeploymentStack
	case "ResourceGroup":
		poller, err := stackClient.BeginCreateOrUpdateAtResourceGroup(ctx, executionTarget.GetResourceGroup(), deploymentStackName, stack, nil)
		if err != nil {
			if isStackInProgressError(err) {
				logger.V(1).Info("Deployment stack already being updated by a concurrent run, waiting for it to complete.", "stack", deploymentStackName)
				existingOutput, waitErr := waitForExistingStackAtResourceGroup(ctx, stackClient, executionTarget.GetResourceGroup(), deploymentStackName)
				if waitErr != nil {
					return nil, nil, waitErr
				}
				return existingOutput, nil, commit(existingOutput)
			}
			return nil, nil, fmt.Errorf("failed to create or update deployment stack at resource group scope: %w", err)
		}
		result, err := poller.PollUntilDone(ctx, nil)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to wait for deployment stack at resource group scope: %w", err)
		}
		output = result.DeploymentStack
	default:
		return nil, nil, fmt.Errorf("invalid deployment level: %s", step.DeploymentLevel)
	}

	// The deployment stack creates an underlying deployment whose name differs from the stack name.
	// Extract the actual deployment name from the stack response to fetch operation details.
	var details DetailsProducer
	if output.Properties != nil && output.Properties.DeploymentID != nil {
		underlyingDeploymentName := (*output.Properties.DeploymentID)[strings.LastIndex(*output.Properties.DeploymentID, "/")+1:]
		switch step.DeploymentLevel {
		case "Subscription":
			details = DetermineOperationsForSubscriptionDeployment(getOperationsClient, executionTarget.GetSubscriptionID(), underlyingDeploymentName)
		case "ResourceGroup":
			details = DetermineOperationsForResourceGroupDeployment(getOperationsClient, executionTarget.GetSubscriptionID(), executionTarget.GetResourceGroup(), underlyingDeploymentName)
		}
	}

	if output.Properties.Outputs != nil {
		if outputMap, ok := output.Properties.Outputs.(map[string]any); ok {
			returnMap := ArmOutput{}
			for k, v := range outputMap {
				returnMap[k] = v
			}
			return returnMap, details, commit(returnMap)
		}
	}
	return nil, details, nil
}

// isStackInProgressError reports whether err indicates that an ARM deployment
// stack is currently being updated by another concurrent operation. ARM does not
// allow two simultaneous updates on the same stack; two pipeline runs using the
// same deterministic stack name will collide. The safe response is to wait for
// the existing operation to complete rather than fail.
//
// ARM surfaces this as 409 OperationNotAllowed when a stack update is in-flight,
// and as 409 ConflictingConcurrentWriteNotAllowed in other concurrent-write cases.
func isStackInProgressError(err error) bool {
	var respErr *azcore.ResponseError
	if !errors.As(err, &respErr) || respErr.StatusCode != http.StatusConflict {
		return false
	}
	return strings.EqualFold(respErr.ErrorCode, "OperationNotAllowed") ||
		strings.EqualFold(respErr.ErrorCode, "ConflictingConcurrentWriteNotAllowed")
}

// stackPollInterval is the delay between status polls while waiting for a concurrent
// stack operation to complete. It is a variable so tests can override it.
var stackPollInterval = 15 * time.Second

// stackTerminalStates is the set of provisioning states in which no further polling
// is needed. Any state not in this set is treated as still in-progress.
var stackTerminalStates = map[armdeploymentstacks.DeploymentStackProvisioningState]bool{
	armdeploymentstacks.DeploymentStackProvisioningStateSucceeded: true,
	armdeploymentstacks.DeploymentStackProvisioningStateFailed:    true,
	armdeploymentstacks.DeploymentStackProvisioningStateCanceled:  true,
}

// stackOutputsFromProperties extracts the deployment outputs from stack properties.
func stackOutputsFromProperties(props *armdeploymentstacks.DeploymentStackProperties) ArmOutput {
	if props == nil || props.Outputs == nil {
		return nil
	}
	outputMap, ok := props.Outputs.(map[string]any)
	if !ok {
		return nil
	}
	result := ArmOutput{}
	for k, v := range outputMap {
		result[k] = v
	}
	return result
}

// waitForExistingStackAtResourceGroup polls a resource-group-scoped deployment stack
// until it reaches a terminal state and returns its outputs. It is called when a
// concurrent pipeline run is already updating the same stack.
func waitForExistingStackAtResourceGroup(ctx context.Context, stackClient *armdeploymentstacks.Client, resourceGroup, stackName string) (ArmOutput, error) {
	logger := logr.FromContextOrDiscard(ctx)
	for {
		resp, err := stackClient.GetAtResourceGroup(ctx, resourceGroup, stackName, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to get existing deployment stack %q: %w", stackName, err)
		}
		state := armdeploymentstacks.DeploymentStackProvisioningState("")
		if resp.Properties != nil && resp.Properties.ProvisioningState != nil {
			state = *resp.Properties.ProvisioningState
		}
		if stackTerminalStates[state] {
			if state != armdeploymentstacks.DeploymentStackProvisioningStateSucceeded {
				return nil, fmt.Errorf("concurrent deployment stack %q reached terminal state %q", stackName, state)
			}
			logger.V(1).Info("Concurrent deployment stack succeeded; reusing its outputs.", "stack", stackName)
			return stackOutputsFromProperties(resp.Properties), nil
		}
		logger.V(1).Info("Waiting for concurrent deployment stack to reach a terminal state.", "stack", stackName, "state", state)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(stackPollInterval):
		}
	}
}

// waitForExistingStackAtSubscription polls a subscription-scoped deployment stack
// until it reaches a terminal state and returns its outputs.
func waitForExistingStackAtSubscription(ctx context.Context, stackClient *armdeploymentstacks.Client, stackName string) (ArmOutput, error) {
	logger := logr.FromContextOrDiscard(ctx)
	for {
		resp, err := stackClient.GetAtSubscription(ctx, stackName, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to get existing deployment stack %q: %w", stackName, err)
		}
		state := armdeploymentstacks.DeploymentStackProvisioningState("")
		if resp.Properties != nil && resp.Properties.ProvisioningState != nil {
			state = *resp.Properties.ProvisioningState
		}
		if stackTerminalStates[state] {
			if state != armdeploymentstacks.DeploymentStackProvisioningStateSucceeded {
				return nil, fmt.Errorf("concurrent deployment stack %q reached terminal state %q", stackName, state)
			}
			logger.V(1).Info("Concurrent deployment stack succeeded; reusing its outputs.", "stack", stackName)
			return stackOutputsFromProperties(resp.Properties), nil
		}
		logger.V(1).Info("Waiting for concurrent deployment stack to reach a terminal state.", "stack", stackName, "state", state)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(stackPollInterval):
		}
	}
}

type stackInputs struct {
	Stack           *armdeploymentstacks.DeploymentStack
	DeploymentLevel string
	ResourceGroup   string
	StepName        string
}
