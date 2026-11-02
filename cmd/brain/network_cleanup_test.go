package main

import (
	"context"
	"errors"
	"testing"

	dockercontainer "github.com/docker/docker/api/types/container"
	dockernetwork "github.com/docker/docker/api/types/network"
)

func TestRemoveProjectNetworkDisconnectsOnlyBrainAndStopsOnFailure(t *testing.T) {
	for _, fail := range []bool{false, true} {
		client := &fakeDockerClient{
			networkInspectResponse: dockernetwork.Inspect{
				ID: "project-network", Name: "demo-app-net",
				Labels: managedLabels(managedResourceMetadata{ProjectName: "demo-app", Role: resourceRoleProjectNetwork}),
			},
			containerInspectResponse: dockercontainer.InspectResponse{
				NetworkSettings: &dockercontainer.NetworkSettings{Networks: map[string]*dockernetwork.EndpointSettings{
					"demo-app-net": {}, "other-project-net": {}, "ovek-net": {},
				}},
			},
		}
		if fail {
			client.networkDisconnectErr = errors.New("disconnect failed")
		}
		runtime := newDockerRuntime(client)
		runtime.hostname = func() (string, error) { return "brain-self", nil }
		err := runtime.RemoveProjectNetwork(context.Background(), "demo-app")
		if (err != nil) != fail {
			t.Fatalf("fail=%v: %v", fail, err)
		}
		if client.networkDisconnectNetwork != "project-network" || client.networkDisconnectID != "brain-self" {
			t.Fatalf("wrong endpoint disconnected: %+v", client)
		}
		if fail && client.networkRemoveID != "" {
			t.Fatal("removed network despite failed Brain detachment")
		}
		if !fail && client.networkRemoveID != "project-network" {
			t.Fatal("network not removed after Brain detachment")
		}
	}
}

func TestRemoveProjectNetworkDoesNotDetachWhenBrainIsNotConnected(t *testing.T) {
	client := &fakeDockerClient{networkInspectResponse: dockernetwork.Inspect{
		ID: "project-network", Name: "demo-app-net",
		Labels: managedLabels(managedResourceMetadata{ProjectName: "demo-app", Role: resourceRoleProjectNetwork}),
	}}
	runtime := newDockerRuntime(client)
	runtime.hostname = func() (string, error) { return "brain-self", nil }
	if err := runtime.RemoveProjectNetwork(context.Background(), "demo-app"); err != nil {
		t.Fatal(err)
	}
	if client.networkDisconnectID != "" {
		t.Fatal("attempted to detach an absent endpoint")
	}
}
