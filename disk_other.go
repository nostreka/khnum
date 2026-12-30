//go:build !linux && !darwin

package main

const canMeasureMounts = false

func measureMount(mount string) MountReading {
	return MountReading{Mount: mount, Outcome: mountUnmeasured}
}
