//go:build race

package main

// raceBuild is true under -race, where every process start pays the race
// runtime's initialization (over a second for this binary), so wall-clock
// bounds on a whole process do not measure the code under test.
const raceBuild = true
