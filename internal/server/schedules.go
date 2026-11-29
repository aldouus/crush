package server

import (
	"errors"
	"net/http"

	"github.com/taigrr/crush/internal/proto"
	"github.com/taigrr/crush/internal/schedule"
)

// swag resolves the types in the annotations below through these imports.
var _ schedule.Job

// handleGetSchedules lists every scheduled wake-up (loops and cron jobs).
//
//	@Summary		List scheduled wake-ups
//	@Tags			schedules
//	@Produce		json
//	@Success		200	{array}		schedule.Job
//	@Failure		500	{object}	proto.Error
//	@x-crush-scope	"never"
//	@Router			/schedules [get]
func (c *controllerV1) handleGetSchedules(w http.ResponseWriter, r *http.Request) {
	jobs, err := c.backend.ListSchedules("")
	c.respond(w, r, jobs, err)
}

// handleDeleteSchedule deletes a scheduled wake-up.
//
//	@Summary		Delete scheduled wake-up
//	@Tags			schedules
//	@Param			jid	path	string	true	"Schedule ID"
//	@Success		200
//	@Failure		404	{object}	proto.Error
//	@x-crush-scope	"never"
//	@Router			/schedules/{jid} [delete]
func (c *controllerV1) handleDeleteSchedule(w http.ResponseWriter, r *http.Request) {
	if err := c.backend.DeleteSchedule(r.PathValue("jid"), ""); err != nil {
		c.scheduleError(w, r, err)
	}
}

// handlePostSchedulePause pauses or resumes a scheduled wake-up.
//
//	@Summary		Pause or resume scheduled wake-up
//	@Tags			schedules
//	@Accept			json
//	@Param			jid		path	string				true	"Schedule ID"
//	@Param			request	body	proto.SchedulePause	true	"Pause state"
//	@Success		200
//	@Failure		400	{object}	proto.Error
//	@Failure		404	{object}	proto.Error
//	@x-crush-scope	"never"
//	@Router			/schedules/{jid}/pause [post]
func (c *controllerV1) handlePostSchedulePause(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeJSON[proto.SchedulePause](c, w, r)
	if !ok {
		return
	}
	if err := c.backend.SetSchedulePaused(r.PathValue("jid"), req.Paused); err != nil {
		c.scheduleError(w, r, err)
	}
}

func (c *controllerV1) scheduleError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, schedule.ErrNotFound) {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	c.handleError(w, r, err)
}
