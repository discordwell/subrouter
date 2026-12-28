package proxy

import ()

// PATCHES §31, R3 fix 8: tests for five mutations the round-2 review found no
// test would notice. Each was watched failing with its mutation applied (the
// mutation is named in the test's comment) and passes without it.
