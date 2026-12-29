package main

import "time"

// oldestGoodSupervisor is the day of the oldest supervisor with which this build does all that it does on a usual day. An older one has
// to be renewed, and sr status says so with olderSupervisorsLack. Whoever changes what the two say to each other raises it and says
// there what does not work until then. What the one of 2026-11-22 lacks bites only when the program's file is ruined and its worker
// dies at the same time, or when a worker hangs, which costs a minute. None before it was tried with builds of 2026-12.
var oldestGoodSupervisor = time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC)

const olderSupervisorsLack = "an update may not come into service with it"
