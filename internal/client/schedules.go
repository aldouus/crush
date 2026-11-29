package client

import (
	"context"
	"fmt"

	"github.com/taigrr/crush/internal/proto"
	"github.com/taigrr/crush/internal/schedule"
)

// ListSchedules retrieves every scheduled wake-up on the server.
func (c *Client) ListSchedules(ctx context.Context) ([]schedule.Job, error) {
	//nolint:bodyclose // body closed by checkResponse/decodeResponse
	rsp, err := c.get(ctx, "/schedules", nil, nil)
	return decodeResponse[[]schedule.Job](rsp, err, "list schedules")
}

// DeleteSchedule removes a scheduled wake-up.
func (c *Client) DeleteSchedule(ctx context.Context, id string) error {
	rsp, err := c.delete(ctx, fmt.Sprintf("/schedules/%s", id), nil, nil)
	return checkResponse(rsp, err, "delete schedule")
}

// SetSchedulePaused pauses or resumes a scheduled wake-up.
func (c *Client) SetSchedulePaused(ctx context.Context, id string, paused bool) error {
	rsp, err := c.post(ctx, fmt.Sprintf("/schedules/%s/pause", id), nil, jsonBody(proto.SchedulePause{Paused: paused}), jsonHeader())
	return checkResponse(rsp, err, "pause schedule")
}
