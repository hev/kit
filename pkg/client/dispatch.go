package client

import (
	"context"
	"os"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/hevdnet"
	orders "github.com/hev/kit/pkg/orders/v1"
)

type Dispatch struct{ t *transport }

type Order struct{ Name, Host, Repo, Body, Harness string }

type Receipt struct {
	Name    string `json:"name"`
	Host    string `json:"host"`
	Message string `json:"message"`
	Tag     string `json:"tag"`
	Harness string `json:"harness,omitempty"`
	Model   string `json:"model,omitempty"`
}

type Run struct {
	Name  string `json:"name"`
	Host  string `json:"host"`
	Repo  string `json:"repo"`
	State string `json:"state"`
	PR    string `json:"pr,omitempty"`
}

type Inventory struct {
	Rows      []Run  `json:"rows"`
	Reachable bool   `json:"reachable"`
	Error     string `json:"error,omitempty"`
}

type Response struct {
	Active   bool              `json:"active"`
	Files    map[string]string `json:"files,omitempty"`
	Message  string            `json:"message,omitempty"`
	SteerID  string            `json:"steer_id,omitempty"`
	Delivery string            `json:"delivery,omitempty"`
}

type Closure struct {
	Name         string `json:"name"`
	Host         string `json:"host"`
	State        string `json:"state"`
	Message      string `json:"message"`
	ClosedReason string `json:"closed_reason"`
}

func (d Dispatch) call(ctx context.Context, out any, args ...string) error {
	flags := []string{"dispatch", "--json"}
	if d.t.workspace != "" {
		flags = append(flags, "--workspace", d.t.workspace)
	}
	if d.t.host != "" {
		flags = append(flags, "--host", d.t.host)
	}
	return d.t.cli(ctx, out, "", append(flags, args...)...)
}

func (d Dispatch) Submit(ctx context.Context, o Order) (Receipt, error) {
	var out Receipt
	if o.Host == "" {
		o.Host = d.t.host
	}
	if !hevdnet.ValidHostName(o.Host) || d.t.host != "" && d.t.host != o.Host || !identifier(o.Repo) || !present(o.Body) {
		return out, ErrInvalid
	}
	spec := map[string]any{"name": o.Name, "repo": o.Repo, "host": o.Host}
	if o.Harness != "" {
		spec["harness"] = o.Harness
	}
	doc, err := orders.Document(spec, o.Body)
	if err != nil {
		return out, ErrInvalid
	}
	if id, host, err := orders.Destination(doc); err != nil || id != o.Name || host != o.Host {
		return out, ErrInvalid
	}
	file, err := os.CreateTemp("", "kit-order-*.md")
	if err != nil {
		return out, ErrTransport
	}
	defer os.Remove(file.Name())
	_, err = file.WriteString(doc)
	if closeErr := file.Close(); err != nil || closeErr != nil {
		return out, ErrTransport
	}
	err = d.call(ctx, &out, file.Name())
	return out, err
}

func (d Dispatch) List(ctx context.Context) (map[string]Inventory, error) {
	var out map[string]Inventory
	err := d.call(ctx, &out, "ls", "--all")
	for host, inv := range out {
		inv.Error = diagnostic(inv.Error)
		out[host] = inv
	}
	return out, err
}

func (d Dispatch) Show(ctx context.Context, name string) (Response, error) {
	var out Response
	if !dispatch.ValidName(name) {
		return out, ErrInvalid
	}
	err := d.call(ctx, &out, "show", name)
	return out, err
}

func (d Dispatch) Say(ctx context.Context, name, note string) (Response, error) {
	var out Response
	if !dispatch.ValidName(name) || !present(note) {
		return out, ErrInvalid
	}
	err := d.call(ctx, &out, "say", name, "--", note)
	return out, err
}

func (d Dispatch) Close(ctx context.Context, name, reason string) (Closure, error) {
	var out Closure
	if !dispatch.ValidName(name) || !present(reason) {
		return out, ErrInvalid
	}
	err := d.call(ctx, &out, "close", name, "--reason="+reason)
	return out, err
}
