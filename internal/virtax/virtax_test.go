package virtax

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/wellavelino/vx-ramify/internal/run"
)

type fakeRunner struct {
	fn func(ctx context.Context, c run.Cmd) error
}

func (f fakeRunner) Run(ctx context.Context, c run.Cmd) error { return f.fn(ctx, c) }

func TestSelectMachines(t *testing.T) {
	all := []Machine{
		{
			ID: "m_1", Name: "app", Phase: PhaseRunning,
			Labels: map[string]string{"stack": "shop"},
			Shape: struct {
				Devices []struct {
					Kind    string   `json:"kind"`
					Name    string   `json:"name"`
					Network string   `json:"network"`
					Address string   `json:"address"`
					Names   []string `json:"names"`
				} `json:"devices"`
			}{Devices: []struct {
				Kind    string   `json:"kind"`
				Name    string   `json:"name"`
				Network string   `json:"network"`
				Address string   `json:"address"`
				Names   []string `json:"names"`
			}{{Kind: "net", Name: "eth0", Network: "net_1", Address: "10.64.0.2", Names: []string{"app"}}}},
		},
		{
			ID: "m_2", Name: "db", Phase: PhaseRunning,
			Labels: map[string]string{"stack": "shop"},
			Shape: struct {
				Devices []struct {
					Kind    string   `json:"kind"`
					Name    string   `json:"name"`
					Network string   `json:"network"`
					Address string   `json:"address"`
					Names   []string `json:"names"`
				} `json:"devices"`
			}{Devices: []struct {
				Kind    string   `json:"kind"`
				Name    string   `json:"name"`
				Network string   `json:"network"`
				Address string   `json:"address"`
				Names   []string `json:"names"`
			}{{Kind: "net", Name: "eth0", Network: "net_1", Address: "10.64.0.3", Names: []string{"db"}}}},
		},
		{ID: "m_3", Name: "old", Phase: PhaseStopped, Labels: map[string]string{"stack": "shop"}},
	}

	got, err := SelectMachines(all, []string{"app", "m_2"}, "", "")
	if err != nil || len(got) != 2 || got[0].ID != "m_1" || got[1].ID != "m_2" {
		t.Fatalf("by machine: got %v err %v", got, err)
	}
	got, err = SelectMachines(all, nil, "net_1", "")
	if err != nil || len(got) != 2 {
		t.Fatalf("by network: got %v err %v", got, err)
	}
	got, err = SelectMachines(all, nil, "", "stack=shop")
	if err != nil || len(got) != 2 {
		t.Fatalf("by label: got %v err %v", got, err)
	}
	if _, err := SelectMachines(all, []string{"old"}, "", ""); err == nil {
		t.Fatal("expected error for stopped machine")
	}
	if _, err := SelectMachines(all, []string{"app"}, "net_1", ""); err == nil {
		t.Fatal("expected error when combining selectors")
	}
	if _, err := SelectMachines(all, nil, "", "absent="); err == nil {
		t.Fatal("expected absent= label not to match machines lacking the label key")
	}
}

func TestClientQueryAndNotFound(t *testing.T) {
	c := &Client{Runner: fakeRunner{fn: func(_ context.Context, cmd run.Cmd) error {
		if cmd.Args[0] == "machine" && cmd.Args[1] == "list" {
			return json.NewEncoder(cmd.Stdout).Encode(map[string]any{
				"machines": []map[string]any{{"id": "m_1", "name": "app", "phase": "running"}},
			})
		}
		if cmd.Args[0] == "disk" && cmd.Args[1] == "remove" {
			return &run.ExitError{Cmd: cmd.String(), Code: exitNotFound}
		}
		return errors.New("unexpected: " + strings.Join(cmd.Args, " "))
	}}, Log: io.Discard}

	list, err := c.Machines(context.Background())
	if err != nil || len(list) != 1 || list[0].ID != "m_1" {
		t.Fatalf("Machines = %v, %v", list, err)
	}
	if err := c.RemoveDisk(context.Background(), "d_missing"); err != nil {
		t.Fatalf("RemoveDisk should ignore ErrNotFound: %v", err)
	}
}
