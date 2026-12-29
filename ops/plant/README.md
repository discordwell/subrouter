# plant: which test is needed

It puts some 76,000 small mistakes into a copy of the program, one switch for each, and looks who notices when one is on: every Go test by itself, every story of the net (`internal/edge`) and one world of each kind. A test that sees nothing which the net or another test does not see too is needless, as far as these mistakes tell.

    cd ops
    go run ./plant -out ~/plant -package internal/relay                              # plays until every fault there was played
    go run ./plant -out ~/plant -package internal/proxy,cmd/subrouter -minutes 120   # stops earlier. The same command goes on
    go run ./plant -out ~/plant -package internal/proxy -part 3/8                    # one of eight machines
    go run ./plant -out ~/plant -answer                                              # weighs again what lies in the folder
    go run ./plant -out ~/plant -answer -without cut.txt                             # what nobody sees any more when these tests go
    go run ./plant -out ~/plant -patch mine.patch                                    # who notices a mistake of your own, in three minutes
    go run ./plant -out ~/plant -show FAULT                                          # one fault as a patch, for EDGE_FAULT or patch -p1

For several machines, play one until it says that each test has run with nothing planted, copy its `controls-1of8.jsonl` into the folder of each, and at the end all `rounds-*.jsonl` into one folder for `-answer`. It needs Linux and `kernel.apparmor_restrict_unprivileged_userns=0`, as the net does. Each run sits in a box with a network and a `/tmp` of its own and a disk that it can only read, so no fault reaches a login or a provider.

| File | One line for |
|---|---|
| `tests.tsv` | each test: its lines and seconds, the faults that it sees and sees alone, who covers it, its mark, the verdict |
| `files.tsv` | each test file: the lines of its needless tests, and of the helpers that go with them |
| `faults.tsv`, `seen.tsv` | each fault and who sees it, and each pair of a fault and a test |
| `functions.tsv` | each function, those with the most faults that nobody sees first: there a story is missing |
| `curve.tsv` | how many lines of tests keep how much of what only tests see |
| `trust.tsv` | the risks that a part of the rounds foretold, beside what the others then showed |

**The faults.** A condition that never or always holds, half a condition, `<` for `<=`, plus for minus, a call, an assignment, a header or a lock left out, an error lost, an answer turned round, a number that decides something doubled. A quarter of the time goes evenly over all functions, and the rest to the faults that are likeliest to decide about a test that is still open. Left out is what no user would notice: the words of the log and of a message, what only tidies up (a deferred `Close`, the end of a context), buffer sizes, permissions, the number of a status, and functions that only make text. A fault that changed nothing in any run (`<` for `<=`, and the two were never equal) is not played, and `faults.tsv` says so.

**The verdicts.** `needed`: it alone sees a fault. `one of`: several see one, and this is the cheapest of them. `needless`: it met ten faults or all that it can, the net or a test that stays sees whatever it sees, and the chance is below a tenth (`-risk`) that a fault still to be played shows otherwise. `undecided`: play on. `blind`: what it guards is planted nowhere, as a text, a page, a script or the source itself. `not asked`: it was red with nothing planted, or it does not play here.

**Before you cut.** `needless` names what to read, not what to delete. The machine breaks only what is there. A test that guards against something that somebody adds, such as a condition on one kind of input, a limit or a wrong value, looks needless and may not be: on 2026-12-29 that was so for 6 of 16 needless tests. So read the test and its mark (the comment, the commit or `docs/design/promises.md` names a bug or a promise), write the mistake that it fears as a patch, and see with `-patch` who else notices. Entries of lists, races, and what only a Mac does are planted nowhere.
