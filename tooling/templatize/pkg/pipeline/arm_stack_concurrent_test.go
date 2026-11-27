// Copyright 2026 Microsoft Corporation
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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeploymentstacks"
)

// azcoreTransporter wraps any http.RoundTripper so it satisfies policy.Transporter.
// The azcore SDK transport interface uses Do, not RoundTrip.
type azcoreTransporter struct{ rt http.RoundTripper }

func (t azcoreTransporter) Do(req *http.Request) (*http.Response, error) { return t.rt.RoundTrip(req) }

// stackStateTransport is a fake HTTP round-tripper that returns a sequence of
// DeploymentStack JSON responses, one per GET request. After all states are
// exhausted the last one is repeated.
type stackStateTransport struct {
	states  []armdeploymentstacks.DeploymentStackProvisioningState
	outputs string // raw JSON for the "outputs" field, e.g. `{"key":{"value":"v"}}`
	call    int
}

func (t *stackStateTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	state := t.states[min(t.call, len(t.states)-1)]
	t.call++
	outputs := t.outputs
	if outputs == "" {
		outputs = "null"
	}
	body := fmt.Sprintf(`{"name":"stack","properties":{"provisioningState":%q,"outputs":%s}}`,
		state, outputs)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewBufferString(body)),
	}, nil
}

func newStackClientFromTransport(t *testing.T, transport *stackStateTransport) *armdeploymentstacks.Client {
	t.Helper()
	client, err := armdeploymentstacks.NewClient("subscription", &azfake.TokenCredential{}, &azcorearm.ClientOptions{
		ClientOptions: azcore.ClientOptions{
			Retry:     policy.RetryOptions{MaxRetries: -1},
			Transport: azcoreTransporter{transport},
		},
	})
	require.NoError(t, err)
	return client
}

func TestIsStackInProgressError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "OperationNotAllowed 409 is in-progress",
			err:  &azcore.ResponseError{StatusCode: http.StatusConflict, ErrorCode: "OperationNotAllowed"},
			want: true,
		},
		{
			name: "ConflictingConcurrentWriteNotAllowed 409 is in-progress",
			err:  &azcore.ResponseError{StatusCode: http.StatusConflict, ErrorCode: "ConflictingConcurrentWriteNotAllowed"},
			want: true,
		},
		{
			name: "unrelated 409 is not in-progress",
			err:  &azcore.ResponseError{StatusCode: http.StatusConflict, ErrorCode: "ResourceGroupBeingDeleted"},
			want: false,
		},
		{
			name: "404 is not in-progress",
			err:  &azcore.ResponseError{StatusCode: http.StatusNotFound, ErrorCode: "OperationNotAllowed"},
			want: false,
		},
		{
			name: "nil is not in-progress",
			err:  nil,
			want: false,
		},
		{
			name: "generic error is not in-progress",
			err:  errors.New("generic"),
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isStackInProgressError(tc.err))
		})
	}
}

func TestStackOutputsFromProperties(t *testing.T) {
	t.Run("nil properties returns nil", func(t *testing.T) {
		assert.Nil(t, stackOutputsFromProperties(nil))
	})

	t.Run("nil Outputs returns nil", func(t *testing.T) {
		assert.Nil(t, stackOutputsFromProperties(&armdeploymentstacks.DeploymentStackProperties{}))
	})

	t.Run("non-map Outputs returns nil", func(t *testing.T) {
		props := &armdeploymentstacks.DeploymentStackProperties{Outputs: "unexpected-string"}
		assert.Nil(t, stackOutputsFromProperties(props))
	})

	t.Run("map Outputs is converted to ArmOutput", func(t *testing.T) {
		props := &armdeploymentstacks.DeploymentStackProperties{
			Outputs: map[string]any{
				"acrName": map[string]any{"value": "myacr"},
				"rgId":    map[string]any{"value": "/subscriptions/..."},
			},
		}
		result := stackOutputsFromProperties(props)
		require.NotNil(t, result)
		assert.Equal(t, map[string]any{"value": "myacr"}, result["acrName"])
		assert.Equal(t, map[string]any{"value": "/subscriptions/..."}, result["rgId"])
	})
}

func TestWaitForExistingStackAtResourceGroup(t *testing.T) {
	original := stackPollInterval
	stackPollInterval = time.Millisecond
	t.Cleanup(func() { stackPollInterval = original })

	t.Run("returns outputs after transient deploying states", func(t *testing.T) {
		transport := &stackStateTransport{
			states: []armdeploymentstacks.DeploymentStackProvisioningState{
				armdeploymentstacks.DeploymentStackProvisioningStateDeploying,
				armdeploymentstacks.DeploymentStackProvisioningStateDeploying,
				armdeploymentstacks.DeploymentStackProvisioningStateSucceeded,
			},
			outputs: `{"key":{"value":"v"}}`,
		}
		client := newStackClientFromTransport(t, transport)

		result, err := waitForExistingStackAtResourceGroup(context.Background(), client, "rg", "stack")

		require.NoError(t, err)
		assert.Equal(t, 3, transport.call, "expected three GET calls")
		require.NotNil(t, result)
	})

	t.Run("errors when concurrent stack fails", func(t *testing.T) {
		transport := &stackStateTransport{
			states: []armdeploymentstacks.DeploymentStackProvisioningState{
				armdeploymentstacks.DeploymentStackProvisioningStateDeploying,
				armdeploymentstacks.DeploymentStackProvisioningStateFailed,
			},
		}
		client := newStackClientFromTransport(t, transport)

		_, err := waitForExistingStackAtResourceGroup(context.Background(), client, "rg", "stack")

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed")
	})

	t.Run("errors when concurrent stack is canceled", func(t *testing.T) {
		transport := &stackStateTransport{
			states: []armdeploymentstacks.DeploymentStackProvisioningState{
				armdeploymentstacks.DeploymentStackProvisioningStateCanceled,
			},
		}
		client := newStackClientFromTransport(t, transport)

		_, err := waitForExistingStackAtResourceGroup(context.Background(), client, "rg", "stack")

		require.Error(t, err)
		assert.Contains(t, err.Error(), "canceled")
	})

	t.Run("respects context cancellation while polling", func(t *testing.T) {
		transport := &stackStateTransport{
			states: []armdeploymentstacks.DeploymentStackProvisioningState{
				armdeploymentstacks.DeploymentStackProvisioningStateDeploying,
			},
		}
		client := newStackClientFromTransport(t, transport)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := waitForExistingStackAtResourceGroup(ctx, client, "rg", "stack")

		require.Error(t, err)
	})
}
