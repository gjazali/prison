package session

import (
	"context"

	"prison/internal/broker/brokerlog"
	"prison/internal/broker/control"
)

type fakeBroker struct {
	control.BrokerControl
	status           control.Status
	statusErr        error
	statusCalls      int
	listened         []string
	updatedProjects  []string
	projectEgress    control.ProjectEgress
	egressUpdates    []control.TempEgressUpdate
	publishedBoxes   []string
	publishRequests  []control.PublishRequest
	unpublishedBoxes []string
	reloadCalls      int
	reloadErr        error
	unlockedWith     []string
	unlockErr        error
	logEntries       []brokerlog.Entry
	logErr           error
}

func (b *fakeBroker) Alive(context.Context) bool { return true }

func (b *fakeBroker) Status(context.Context) (*control.Status, error) {
	b.statusCalls++
	if b.statusErr != nil {
		return nil, b.statusErr
	}
	copyStatus := b.status
	return &copyStatus, nil
}

func (b *fakeBroker) Listen(
	_ context.Context, address string,
) (*control.Listener, error) {
	b.listened = append(b.listened, address)
	return &control.Listener{Address: address, Bound: true}, nil
}

func (b *fakeBroker) UpdateProject(
	_ context.Context, projectID string, _ control.ProjectUpdate,
) error {
	b.updatedProjects = append(b.updatedProjects, projectID)
	return nil
}

func (b *fakeBroker) ProjectEgress(
	context.Context, string,
) (*control.ProjectEgress, error) {
	copyEgress := b.projectEgress
	return &copyEgress, nil
}

func (b *fakeBroker) UpdateProjectEgress(
	_ context.Context, _ string, update control.TempEgressUpdate,
) (*control.ProjectEgress, error) {
	b.egressUpdates = append(b.egressUpdates, update)
	return &control.ProjectEgress{}, nil
}

func (b *fakeBroker) ProjectEnvironment(
	context.Context, string,
) ([]string, error) {
	return nil, nil
}

func (b *fakeBroker) Publish(
	_ context.Context, box string, request control.PublishRequest,
) error {
	b.publishedBoxes = append(b.publishedBoxes, box)
	b.publishRequests = append(b.publishRequests, request)
	return nil
}

func (b *fakeBroker) Unpublish(_ context.Context, box string) error {
	b.unpublishedBoxes = append(b.unpublishedBoxes, box)
	return nil
}

func (b *fakeBroker) Reload(context.Context) error {
	b.reloadCalls++
	return b.reloadErr
}

func (b *fakeBroker) Unlock(_ context.Context, passphrase string) error {
	b.unlockedWith = append(b.unlockedWith, passphrase)
	return b.unlockErr
}

func (b *fakeBroker) Log(
	context.Context, control.LogQuery,
) ([]brokerlog.Entry, error) {
	if b.logErr != nil {
		return nil, b.logErr
	}
	return b.logEntries, nil
}
