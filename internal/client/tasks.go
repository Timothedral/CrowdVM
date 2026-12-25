package client

import "context"

// TaskRequest is the body of PUT /tasks/{taskId}: it asks for a place, or
// with SandboxID and Directory keeps the one that is there. A place not kept
// for 5 minutes is lost.
type TaskRequest struct {
	MemoryGB int `json:"memoryGB"`
	// Key: tasks with the same key use the same folder, one after the other.
	Key       string `json:"key,omitempty"`
	SandboxID string `json:"sandboxId,omitempty"`
	Directory string `json:"directory,omitempty"`
}

// Task (CrowdVM) is a place for one command in a sandbox that many tasks
// share. Start the command with the task's id as its StartKey: it ends with
// the place.
type Task struct {
	ID        string `json:"id"`
	SandboxID string `json:"sandboxId"`
	Directory string `json:"directory"`
	MemoryGB  int    `json:"memoryGB"`
}

// PutTask gets or keeps the place of task id. Codes: no_ready_machine (none
// now: ask again), task_lost, tasks_unavailable.
func (c *Client) PutTask(ctx context.Context, id string, req TaskRequest) (*Task, error) {
	r := put(p("tasks", id), req)
	r.Query = c.orgQuery(nil)
	res, err := call[struct {
		Task Task `json:"task"`
	}](ctx, c, r)
	if err != nil {
		return nil, err
	}
	return &res.Task, nil
}

// DeleteTask gives the place back and ends what still runs in it.
func (c *Client) DeleteTask(ctx context.Context, id string) error {
	_, err := obj(ctx, c, del(p("tasks", id), nil))
	return err
}
