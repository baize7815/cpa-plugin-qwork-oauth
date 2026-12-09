package cpa

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/wenbaolu6666-design/cpa-plugin-qwenwork/internal/pluginabi"
	"github.com/wenbaolu6666-design/cpa-plugin-qwenwork/internal/pluginapi"
)

func TestRegistrationUsesOAuthModelScope(test *testing.T) {
	plugin := NewPlugin(nil)
	result, err := plugin.HandleMethod(pluginabi.MethodPluginRegister, nil)
	if err != nil {
		test.Fatalf("register plugin: %v", err)
	}
	registration, ok := result.(rpcRegistration)
	if !ok {
		test.Fatalf("expected rpcRegistration, got %T", result)
	}
	if registration.Capabilities.ExecutorModelScope != pluginapi.ExecutorModelScopeOAuth {
		test.Fatalf("model scope = %q, want %q", registration.Capabilities.ExecutorModelScope, pluginapi.ExecutorModelScopeOAuth)
	}
}

func TestStaticModelsAreEmpty(test *testing.T) {
	plugin := NewPlugin(nil)
	result, err := plugin.HandleMethod(pluginabi.MethodModelStatic, nil)
	if err != nil {
		test.Fatalf("static models: %v", err)
	}
	response, ok := result.(pluginapi.ModelResponse)
	if !ok {
		test.Fatalf("expected ModelResponse, got %T", result)
	}
	if len(response.Models) != 0 {
		test.Fatalf("static models must be empty, got %d", len(response.Models))
	}
}

func TestAuthModelsFollowCredentialState(test *testing.T) {
	testCases := []struct {
		name        string
		storage     credentialFile
		metadata    map[string]any
		globalRules []string
		wantCount   int
	}{
		{name: "enabled credential exposes catalog", storage: credentialFile{}, wantCount: 14},
		{name: "disabled storage exposes nothing", storage: credentialFile{Disabled: true}, wantCount: 0},
		{name: "disabled metadata exposes nothing", storage: credentialFile{}, metadata: map[string]any{"disabled": true}, wantCount: 0},
		{name: "global wildcard excludes catalog", storage: credentialFile{}, globalRules: []string{"qwenwork/*"}, wantCount: 0},
		{name: "account exclusion removes one model", storage: credentialFile{ExcludedModels: []string{"flash"}}, wantCount: 13},
	}

	for _, testCase := range testCases {
		test.Run(testCase.name, func(test *testing.T) {
			plugin := NewPlugin(nil)
			storageJSON, err := json.Marshal(testCase.storage)
			if err != nil {
				test.Fatalf("marshal storage: %v", err)
			}
			requestJSON, err := json.Marshal(pluginapi.AuthModelRequest{
				AuthID:      "test-account",
				StorageJSON: storageJSON,
				Metadata:    testCase.metadata,
				Host: pluginapi.HostConfigSummary{ExcludedModels: map[string][]string{
					ProviderID: testCase.globalRules,
				}},
			})
			if err != nil {
				test.Fatalf("marshal request: %v", err)
			}
			result, err := plugin.HandleMethod(pluginabi.MethodModelForAuth, requestJSON)
			if err != nil {
				test.Fatalf("auth models: %v", err)
			}
			response, ok := result.(pluginapi.ModelResponse)
			if !ok {
				test.Fatalf("expected ModelResponse, got %T", result)
			}
			if len(response.Models) != testCase.wantCount {
				test.Fatalf("model count = %d, want %d", len(response.Models), testCase.wantCount)
			}
			for _, model := range response.Models {
				if model.ID == "qwenwork/flash" && testCase.wantCount == 13 {
					test.Fatal("excluded model qwenwork/flash is still exposed")
				}
			}
		})
	}
}

func TestAuthRefreshPreservesExcludedModels(test *testing.T) {
	plugin := NewPlugin(nil)
	storageJSON, err := json.Marshal(credentialFile{
		AuthKind:       "local",
		Disabled:       true,
		ExcludedModels: []string{"qwenwork/flash", "qwenwork/pro"},
	})
	if err != nil {
		test.Fatalf("marshal storage: %v", err)
	}
	requestJSON, err := json.Marshal(pluginapi.AuthRefreshRequest{AuthID: "test-account", StorageJSON: storageJSON})
	if err != nil {
		test.Fatalf("marshal request: %v", err)
	}
	result, err := plugin.HandleMethod(pluginabi.MethodAuthRefresh, requestJSON)
	if err != nil {
		test.Fatalf("refresh auth: %v", err)
	}
	response, ok := result.(pluginapi.AuthRefreshResponse)
	if !ok {
		test.Fatalf("expected AuthRefreshResponse, got %T", result)
	}
	var saved credentialFile
	if err := json.Unmarshal(response.Auth.StorageJSON, &saved); err != nil {
		test.Fatalf("decode refreshed storage: %v", err)
	}
	if !reflect.DeepEqual(saved.ExcludedModels, []string{"qwenwork/flash", "qwenwork/pro"}) {
		test.Fatalf("excluded models = %v", saved.ExcludedModels)
	}
}
