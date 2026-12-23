package main

import "github.com/Diptyajeet/tiny-cloud/internal/runtime"

// hiddenCommand runs the internal stages of the container runtime.
func hiddenCommand(name string, args []string) (int, bool) {
	switch name {
	case runtime.ShimCommand:
		return runtime.ShimMain(args), true
	case runtime.InitCommand:
		runtime.InitMain()
	case runtime.ExecCommand:
		runtime.ExecMain()
	}
	return 0, false
}
