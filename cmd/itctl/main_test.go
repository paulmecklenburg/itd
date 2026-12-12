package main

import "testing"

func TestIsStandaloneCmd(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{
			name: "fw recover",
			args: []string{"itctl", "fw", "recover", "-a", "fw.zip"},
			want: true,
		},
		{
			name: "firmware recover with socket flag",
			args: []string{"itctl", "-s", "/tmp/itd/socket", "firmware", "recover", "--mac", "AA:BB:CC:DD:EE:FF"},
			want: true,
		},
		{
			name: "socket-path= form",
			args: []string{"itctl", "--socket-path=/tmp/custom.sock", "fw", "recover", "-a", "fw.zip"},
			want: true,
		},
		{
			name: "fw upg requires itd",
			args: []string{"itctl", "fw", "upg", "-a", "fw.zip"},
			want: false,
		},
		{
			name: "get battery requires itd",
			args: []string{"itctl", "get", "battery"},
			want: false,
		},
		{
			name: "no args",
			args: []string{"itctl"},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isStandaloneCmd(tc.args); got != tc.want {
				t.Fatalf("isStandaloneCmd(%v) = %v, want %v", tc.args, got, tc.want)
			}
		})
	}
}
