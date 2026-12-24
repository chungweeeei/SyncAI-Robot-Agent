package backend

import (
	"context"
	"net/http"
	"net/url"
	"time"
)

// Task statuses (uppercase on the wire). PENDING / PAUSING / CANCELING appear only in POST / DELETE acks.
const (
	TaskInProgress = "IN_PROGRESS"
	TaskPaused     = "PAUSED"
	TaskCompleted  = "COMPLETED"
	TaskFailed     = "FAILED"
	TaskCanceled   = "CANCELED"
)

// Terminal reports whether status is a terminal state.
func Terminal(status string) bool {
	return status == TaskCompleted || status == TaskFailed || status == TaskCanceled
}

// ActiveTask is one entry of GET /api/v1/active_tasks.
// A paused task still shows IN_PROGRESS here; kind / name / map_name may be null (decoded as "").
type ActiveTask struct {
	ID        string    `json:"id"`
	Status    string    `json:"status"`
	StartedAt time.Time `json:"started_at"`
	Source    string    `json:"source"` // DIRECT / SCHEDULE
	Kind      string    `json:"kind"`
	Name      string    `json:"name"`
	MapName   string    `json:"map_name"`
}

// ActiveTasks is the active_tasks response. AsOf is the backend's clock (the list is cached for 1.5 s);
// use it, not the local clock, to compute "how long it has been running".
type ActiveTasks struct {
	Tasks []ActiveTask `json:"tasks"`
	AsOf  time.Time    `json:"as_of"`
}

// StepState is the state of one step in a task.
type StepState struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	ErrorMsg string `json:"error_msg"`
}

// TaskState is the GET /api/v1/tasks/{id} response (live; the only place PAUSED is visible).
// Steps is an empty array when the workflow query fails.
type TaskState struct {
	ID     string      `json:"id"`
	Status string      `json:"status"`
	Steps  []StepState `json:"steps"`
}

// Step is one step of POST /api/v1/tasks. STANDUP / LIEDOWN have no Params.
type Step struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Params any    `json:"params,omitempty"`
}

// TaskRequest is the body of POST /api/v1/tasks; set either Steps or ContinueFrom.
type TaskRequest struct {
	ID           string `json:"id"`
	Steps        []Step `json:"steps,omitempty"`
	ContinueFrom string `json:"continue_from,omitempty"`
	Kind         string `json:"kind,omitempty"`
	Name         string `json:"name,omitempty"`
	MapName      string `json:"map_name,omitempty"`
}

// TaskAck is the response of POST / DELETE / pause / resume: a "request received", not a result.
type TaskAck struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

// Pose is a goal in map coordinates; Theta is an angle, Z is the ground height of the floor it is on.
type Pose struct {
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
	Theta float64 `json:"theta"`
	Z     float64 `json:"z"`
}

// Vertex is a named place on the map. Type is MOVE (ordinary stop) or CHARGE (charging dock).
type Vertex struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Pose
}

// Route is the POST /api/v1/route_preview response. Reachable == false is an answer, not an error.
type Route struct {
	Reachable bool    `json:"reachable"`
	LengthM   float64 `json:"length_m"`
	Code      string  `json:"code"`
	Message   string  `json:"message"`
}

func (c *Client) GetActiveTasks(ctx context.Context) (ActiveTasks, error) {
	var out ActiveTasks
	return out, c.getJSON(ctx, "/api/v1/active_tasks", &out)
}

// GetTaskState queries a single task. 404 (errors.Is ErrNotFound) = does not exist or is not this robot's task.
func (c *Client) GetTaskState(ctx context.Context, id string) (TaskState, error) {
	var out TaskState
	return out, c.getJSON(ctx, taskPath(id), &out)
}

// PostTask dispatches a task. Never retry it automatically: a timeout does not mean it was not sent.
func (c *Client) PostTask(ctx context.Context, req TaskRequest) (TaskAck, error) {
	var out TaskAck
	return out, c.do(ctx, http.MethodPost, "/api/v1/tasks", req, &out)
}

func (c *Client) CancelTask(ctx context.Context, id string) (TaskAck, error) {
	var out TaskAck
	return out, c.do(ctx, http.MethodDelete, taskPath(id), nil, &out)
}

func (c *Client) PauseTask(ctx context.Context, id string) (TaskAck, error) {
	var out TaskAck
	return out, c.do(ctx, http.MethodPost, taskPath(id)+"/pause", nil, &out)
}

func (c *Client) ResumeTask(ctx context.Context, id string) (TaskAck, error) {
	var out TaskAck
	return out, c.do(ctx, http.MethodPost, taskPath(id)+"/resume", nil, &out)
}

// Vertices lists the named places on the map.
func (c *Client) Vertices(ctx context.Context, mapName string) ([]Vertex, error) {
	var out []Vertex
	return out, c.getJSON(ctx, "/api/v1/maps/"+url.PathEscape(mapName)+"/vertices", &out)
}

// RoutePreview asks the planner whether there is a path from the current position to p; the robot does not move.
func (c *Client) RoutePreview(ctx context.Context, p Pose) (Route, error) {
	var out Route
	return out, c.do(ctx, http.MethodPost, "/api/v1/route_preview", p, &out)
}

func taskPath(id string) string { return "/api/v1/tasks/" + url.PathEscape(id) }
