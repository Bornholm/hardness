// Package hostcmd defines the commands a shell does not run itself but hands
// to its host: the page or the server that embeds it. The host decides what a
// name stands for, for instance a request to a server.
//
// The types are exchanged as JSON, byte slices being base64.
package hostcmd

import "context"

// Info declares a host command to the shell.
type Info struct {
	Name string `json:"name"`
	// Description is shown by the help command.
	Description string `json:"description,omitempty"`
	// Stdin tells that the command reads its standard input. The shell
	// reads it to the end before the call, so a command that does not need
	// it must leave this off, or it would swallow the input of the loop it
	// runs in.
	Stdin bool `json:"stdin,omitempty"`
}

// Call is one invocation of a host command.
type Call struct {
	Name string `json:"name"`
	// Args holds the arguments, without the command name.
	Args  []string `json:"args"`
	Stdin []byte   `json:"stdin,omitempty"`
	// Dir is the working directory of the shell. The host does not see the
	// files of the shell: this is informative.
	Dir string `json:"cwd"`
}

// Result is what a host command printed and how it ended.
type Result struct {
	Stdout   []byte `json:"stdout,omitempty"`
	Stderr   []byte `json:"stderr,omitempty"`
	ExitCode int    `json:"exit_code"`
	// Error reports that the host could not run the command at all. The
	// shell prints it on stderr and the command fails.
	Error string `json:"error,omitempty"`
}

// Func runs a host command. It blocks until the command has ended.
type Func func(ctx context.Context, call Call) Result

// Failed returns the result of a command that failed with a message.
func Failed(message string) Result {
	return Result{Stderr: []byte(message + "\n"), ExitCode: 1}
}
