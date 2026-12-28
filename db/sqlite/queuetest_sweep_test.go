package sqlite_test

// queueSweep is the recorded first check per fault index; refresh it with go test -run QueueSuiteNotices -update-sweep.
const queueSweep = `
AfterCommit 1 | queuetest.(*suite).testAfterCommit: t.Fatalf("after the commit: %v, %d jobs", err, counted(t, q))
AfterCommit 2 | queuetest.(*suite).testAfterCommit: t.Fatalf("after the commit: %v, %d jobs", err, counted(t, q))
AfterCommit 3 | queuetest.(*suite).testAfterCommit: t.Fatalf("after the rollback: %v, %d jobs", err, counted(t, q))
AfterCommit 4 | -
ClaimBytes 1 | queuetest.(*suite).setup: t.Fatal(err) #2
ClaimBytes 2 | queuetest.(*suite).setup: t.Fatal(err) #2
ClaimBytes 3 | queuetest.(*suite).setup: t.Fatal(err) #2
ClaimBytes 4 | queuetest.(*suite).setup: t.Fatal(err) #2
ClaimBytes 5 | queuetest.(*suite).setup: t.Fatal(err) #2
ClaimBytes 6 | queuetest.(*suite).setup: t.Fatal(err) #2
ClaimBytes 7 | queuetest.(*suite).setup: t.Fatal(err) #2
ClaimBytes 8 | queuetest.(*suite).setup: t.Fatal(err) #2
ClaimBytes 9 | queuetest.(*suite).testClaimBytes: t.Fatal(err)
ClaimBytes 10 | queuetest.(*suite).testClaimBytes: t.Fatal(err)
ClaimBytes 11 | queuetest.(*suite).testClaimBytes: t.Fatal(err)
ClaimBytes 12 | queuetest.(*suite).testClaimBytes: t.Fatal(err)
ClaimBytes 13 | queuetest.(*suite).testClaimBytes: t.Fatal(err)
ClaimBytes 14 | queuetest.(*suite).testClaimBytes: t.Fatal(err)
ClaimBytes 15 | queuetest.(*suite).testClaimBytes: t.Fatal(err)
ClaimBytes 16 | queuetest.(*suite).testClaimBytes: t.Fatal(err)
ClaimBytes 17 | queuetest.(*suite).testClaimBytes: t.Fatal(err)
ClaimBytes 18 | queuetest.(*suite).testClaimBytes: t.Fatal(err)
ClaimBytes 19 | queuetest.(*suite).testClaimBytes: t.Fatal(err)
ClaimBytes 20 | queuetest.(*suite).testClaimBytes: t.Fatal(err)
ClaimBytes 21 | queuetest.(*suite).testClaimBytes: t.Fatal(err)
ClaimBytes 22 | queuetest.(*suite).testClaimBytes: t.Fatal(err)
ClaimBytes 23 | queuetest.(*suite).testClaimBytes: t.Fatal(err)
ClaimBytes 24 | queuetest.(*suite).testClaimBytes: t.Fatal(err)
ClaimBytes 25 | queuetest.(*suite).testClaimBytes: t.Fatal(err)
ClaimBytes 26 | queuetest.(*suite).testClaimBytes: t.Fatal(err) #2
ClaimBytes 27 | queuetest.(*suite).testClaimBytes: t.Fatal(err) #2
Commands 1 | queuetest.(*suite).setup: t.Fatal(err) #2
Commands 2 | queuetest.(*suite).setup: t.Fatal(err) #2
Commands 3 | queuetest.(*suite).setup: t.Fatal(err) #2
Commands 4 | queuetest.(*suite).setup: t.Fatal(err) #2
Commands 5 | queuetest.(*suite).setup: t.Fatal(err) #2
Commands 6 | queuetest.(*suite).setup: t.Fatal(err) #2
Commands 7 | queuetest.(*suite).setup: t.Fatal(err) #2
Commands 8 | queuetest.(*suite).setup: t.Fatal(err) #2
Commands 9 | queuetest.(*suite).testCommands: t.Fatal(err)
Commands 10 | queuetest.(*suite).testCommands: t.Fatal(err)
Commands 11 | queuetest.(*suite).testCommands: t.Fatal(err)
Commands 12 | queuetest.push: t.Fatal(err)
Commands 13 | queuetest.push: t.Fatal(err)
Commands 14 | queuetest.push: t.Fatal(err)
Commands 15 | queuetest.(*suite).testCommands: t.Fatal(err) #2
Commands 16 | queuetest.(*suite).testCommands: t.Fatal(err) #2
Commands 17 | queuetest.(*suite).testCommands: t.Fatal(err) #2
Commands 18 | queuetest.(*suite).testCommands: t.Fatalf("retry --all --name other = %v", err)
Commands 19 | queuetest.(*suite).testCommands: t.Fatalf("retry --all --name other = %v", err)
Commands 20 | -
Commands 21 | queuetest.push: t.Fatal(err)
Commands 22 | queuetest.push: t.Fatal(err)
Commands 23 | queuetest.push: t.Fatal(err)
Commands 24 | queuetest.(*suite).testCommands: t.Fatal(err) #3
Commands 25 | queuetest.(*suite).testCommands: t.Fatal(err) #3
Commands 26 | queuetest.(*suite).testCommands: t.Fatal(err) #3
Commands 27 | queuetest.rows: t.Fatal(err)
Commands 28 | queuetest.(*suite).testCommands: t.Errorf("queue %v = %v, want a usage error", args, err)
Commands 29 | queuetest.(*suite).testCommands: t.Errorf("queue %v = %v, want a usage error", args, err)
Commands 30 | queuetest.(*suite).testCommands: t.Errorf("queue %v = %v, want a usage error", args, err)
Commands 31 | queuetest.(*suite).testCommands: t.Errorf("queue %v = %v, want a usage error", args, err)
Commands 32 | queuetest.(*suite).testCommands: t.Errorf("queue %v = %v", args, err)
Commands 33 | queuetest.(*suite).testCommands: t.Errorf("queue %v = %v", args, err)
Commands 34 | queuetest.(*suite).testCommands: t.Errorf("queue %v = %v", args, err)
Commands 35 | queuetest.(*suite).testCommands: t.Errorf("queue %v = %v", args, err)
Commands 36 | queuetest.(*suite).testCommands: t.Fatalf("retry --all --name other = %v", err)
Commands 37 | queuetest.(*suite).testCommands: t.Fatalf("retry --all --name other = %v", err)
Commands 38 | queuetest.rows: t.Fatal(err)
Commands 39 | queuetest.(*suite).testCommands: t.Fatalf("retry --all = %v", err)
Commands 40 | queuetest.(*suite).testCommands: t.Fatalf("retry --all = %v", err)
Commands 41 | queuetest.rows: t.Fatal(err)
Commands 42 | queuetest.(*suite).testCommands: t.Fatalf("drop = %v, %d left", err, len(rows(t, e.d)))
Commands 43 | queuetest.(*suite).testCommands: t.Fatalf("work --once = %v, %d left", err, len(rows(t, e.d)))
Commands 44 | queuetest.(*suite).testCommands: t.Fatalf("drop = %v, %d left", err, len(rows(t, e.d)))
Commands 45 | queuetest.(*suite).testCommands: t.Fatalf("drop = %v, %d left", err, len(rows(t, e.d)))
Commands 46 | -
Commands 47 | queuetest.(*suite).testCommands: t.Fatalf("drop = %v, %d left", err, len(rows(t, e.d)))
Commands 48 | queuetest.(*suite).testCommands: t.Fatalf("drop = %v, %d left", err, len(rows(t, e.d)))
Commands 49 | queuetest.rows: t.Fatal(err)
Commands 50 | -
Commands 51 | queuetest.(*suite).testCommands: t.Fatal(err) #4
Commands 52 | -
Commands 53 | queuetest.(*suite).testCommands: t.Fatal(err) #5
Commands 54 | -
Commands 55 | -
Commands 56 | queuetest.(*suite).testCommands: t.Fatal(err) #6
Commands 57 | queuetest.(*suite).testCommands: t.Fatal(err) #6
Commands 58 | queuetest.(*suite).testCommands: t.Fatalf("work --once = %v, %d left", err, len(rows(t, e.d)))
Commands 59 | queuetest.(*suite).testCommands: t.Fatalf("work --once = %v, %d left", err, len(rows(t, e.d)))
Commands 60 | queuetest.(*suite).testCommands: t.Fatalf("work --once = %v, %d left", err, len(rows(t, e.d)))
Commands 61 | queuetest.(*suite).testCommands: t.Fatalf("work --once = %v, %d left", err, len(rows(t, e.d)))
Commands 62 | queuetest.rows: t.Fatal(err)
Commands 63 | queuetest.push: t.Fatal(err)
Commands 64 | queuetest.push: t.Fatal(err)
Commands 65 | queuetest.push: t.Fatal(err)
Commands 66 | queuetest.(*suite).testCommands: t.Fatalf("failing work --once = %v", err)
Commands 67 | queuetest.(*suite).testCommands: t.Fatalf("failing work --once = %v", err)
Commands 68 | -
Commands 69 | -
Commands 70 | queuetest.(*suite).testCommands: t.Fatalf("work = %v", err)
Commands 71 | -
Commands 72 | -
Commands 73 | -
Commands 74 | -
Commands 75 | -
Commands 76 | -
Commands 77 | -
Commands 78 | -
Commands 79 | -
DBError 1 | queuetest.(*suite).setup: t.Fatal(err) #2
DBError 2 | queuetest.(*suite).setup: t.Fatal(err) #2
DBError 3 | queuetest.(*suite).setup: t.Fatal(err) #2
DBError 4 | queuetest.(*suite).setup: t.Fatal(err) #2
DBError 5 | queuetest.(*suite).setup: t.Fatal(err) #2
DBError 6 | queuetest.(*suite).setup: t.Fatal(err) #2
DBError 7 | queuetest.(*suite).setup: t.Fatal(err) #2
DBError 8 | queuetest.(*suite).setup: t.Fatal(err) #2
DBError 9 | queuetest.push: t.Fatal(err)
DBError 10 | queuetest.push: t.Fatal(err)
DBError 11 | queuetest.push: t.Fatal(err)
DBError 12 | queuetest.has: t.Errorf("lacks %q:\n%s", w, s)
DBError 13 | queuetest.rename: t.Fatal(err)
DBError 14 | -
DBError 15 | -
Decode 1 | queuetest.(*suite).setup: t.Fatal(err) #2
Decode 2 | queuetest.(*suite).setup: t.Fatal(err) #2
Decode 3 | queuetest.(*suite).setup: t.Fatal(err) #2
Decode 4 | queuetest.(*suite).setup: t.Fatal(err) #2
Decode 5 | queuetest.(*suite).setup: t.Fatal(err) #2
Decode 6 | queuetest.(*suite).setup: t.Fatal(err) #2
Decode 7 | queuetest.(*suite).setup: t.Fatal(err) #2
Decode 8 | queuetest.(*suite).setup: t.Fatal(err) #2
Decode 9 | queuetest.(*suite).testDecode: t.Fatal(err)
Decode 10 | queuetest.(*suite).testDecode: t.Fatalf("row = %+v", r)
Decode 11 | queuetest.(*suite).testDecode: t.Fatalf("row = %+v", r)
Decode 12 | -
Decode 13 | queuetest.rows: t.Fatal(err)
Delay 1 | queuetest.(*suite).setup: t.Fatal(err) #2
Delay 2 | queuetest.(*suite).setup: t.Fatal(err) #2
Delay 3 | queuetest.(*suite).setup: t.Fatal(err) #2
Delay 4 | queuetest.(*suite).setup: t.Fatal(err) #2
Delay 5 | queuetest.(*suite).setup: t.Fatal(err) #2
Delay 6 | queuetest.(*suite).setup: t.Fatal(err) #2
Delay 7 | queuetest.(*suite).setup: t.Fatal(err) #2
Delay 8 | queuetest.(*suite).setup: t.Fatal(err) #2
Delay 9 | queuetest.(*suite).testDelay: t.Fatal(err)
Delay 10 | -
Delay 11 | queuetest.dueIn: t.Fatalf("dueIn = %v, %v", s, err)
Down 1 | queuetest.(*suite).setup: t.Fatal(err) #2
Down 2 | queuetest.(*suite).setup: t.Fatal(err) #2
Down 3 | queuetest.(*suite).setup: t.Fatal(err) #2
Down 4 | queuetest.(*suite).setup: t.Fatal(err) #2
Down 5 | queuetest.(*suite).setup: t.Fatal(err) #2
Down 6 | queuetest.(*suite).setup: t.Fatal(err) #2
Down 7 | queuetest.(*suite).setup: t.Fatal(err) #2
Down 8 | queuetest.(*suite).setup: t.Fatal(err) #2
Down 9 | -
Down 10 | queuetest.rename: t.Fatal(err)
Down 11 | -
Down 12 | -
Down 13 | -
Down 14 | -
Down 15 | queuetest.rename: t.Fatal(err)
Down 16 | queuetest.(*suite).testDown.func1: t.Fatalf("log:\n%s", logs)
Down 17 | queuetest.rename: t.Fatal(err)
Down 18 | -
Fence 1 | queuetest.(*suite).setup: t.Fatal(err) #2
Fence 2 | queuetest.(*suite).setup: t.Fatal(err) #2
Fence 3 | queuetest.(*suite).setup: t.Fatal(err) #2
Fence 4 | queuetest.(*suite).setup: t.Fatal(err) #2
Fence 5 | queuetest.(*suite).setup: t.Fatal(err) #2
Fence 6 | queuetest.(*suite).setup: t.Fatal(err) #2
Fence 7 | queuetest.(*suite).setup: t.Fatal(err) #2
Fence 8 | queuetest.(*suite).setup: t.Fatal(err) #2
Fence 9 | queuetest.push: t.Fatal(err)
Fence 10 | queuetest.push: t.Fatal(err)
Fence 11 | queuetest.push: t.Fatal(err)
Fence 12 | queuetest.(*suite).testFence: t.Fatal(err)
Fence 13 | queuetest.(*suite).testFence: t.Fatal(err)
Fence 14 | queuetest.(*suite).testFence: t.Fatal(err)
Fence 15 | queuetest.(*suite).testFence: t.Fatal(err)
Fence 16 | queuetest.rows: t.Fatal(err)
Lost 1 | queuetest.(*suite).testLost: t.Fatal(err)
Lost 2 | queuetest.(*suite).testLost: t.Fatal(err)
NearCap 1 | queuetest.(*suite).setup: t.Fatal(err) #2
NearCap 2 | queuetest.(*suite).setup: t.Fatal(err) #2
NearCap 3 | queuetest.(*suite).setup: t.Fatal(err) #2
NearCap 4 | queuetest.(*suite).setup: t.Fatal(err) #2
NearCap 5 | queuetest.(*suite).setup: t.Fatal(err) #2
NearCap 6 | queuetest.(*suite).setup: t.Fatal(err) #2
NearCap 7 | queuetest.(*suite).setup: t.Fatal(err) #2
NearCap 8 | queuetest.(*suite).setup: t.Fatal(err) #2
NearCap 9 | queuetest.(*suite).testNearCap: t.Fatal(err)
NearCap 10 | queuetest.(*suite).testNearCap: t.Fatal(err)
NearCap 11 | queuetest.(*suite).testNearCap: t.Errorf("Work = %d, %v, ran %d numbers; want 2, nil, %d", n, err, ran, len(is.N)+len(fs.F))
NearCap 12 | queuetest.(*suite).testNearCap: t.Errorf("Work = %d, %v, ran %d numbers; want 2, nil, %d", n, err, ran, len(is.N)+len(fs.F))
NearCap 13 | queuetest.(*suite).testNearCap: t.Errorf("Work = %d, %v, ran %d numbers; want 2, nil, %d", n, err, ran, len(is.N)+len(fs.F))
NearCap 14 | queuetest.(*suite).testNearCap: t.Errorf("Work = %d, %v, ran %d numbers; want 2, nil, %d", n, err, ran, len(is.N)+len(fs.F))
NearCap 15 | queuetest.(*suite).testNearCap: t.Errorf("Work = %d, %v, ran %d numbers; want 2, nil, %d", n, err, ran, len(is.N)+len(fs.F))
Panic 1 | queuetest.(*suite).setup: t.Fatal(err) #2
Panic 2 | queuetest.(*suite).setup: t.Fatal(err) #2
Panic 3 | queuetest.(*suite).setup: t.Fatal(err) #2
Panic 4 | queuetest.(*suite).setup: t.Fatal(err) #2
Panic 5 | queuetest.(*suite).setup: t.Fatal(err) #2
Panic 6 | queuetest.(*suite).setup: t.Fatal(err) #2
Panic 7 | queuetest.(*suite).setup: t.Fatal(err) #2
Panic 8 | queuetest.(*suite).setup: t.Fatal(err) #2
Panic 9 | queuetest.push: t.Fatal(err)
Panic 10 | queuetest.push: t.Fatal(err)
Panic 11 | queuetest.push: t.Fatal(err)
Panic 12 | queuetest.(*suite).testPanic: t.Fatal(err)
Panic 13 | -
Panic 14 | -
Panic 15 | queuetest.makeDue: t.Fatal(err)
Panic 16 | queuetest.has: t.Errorf("lacks %q:\n%s", w, s)
Panic 17 | queuetest.(*suite).testPanic: t.Fatalf("failed events = %+v", ev.failed)
Panic 18 | -
Panic 19 | queuetest.rows: t.Fatal(err)
PlantedRow 1 | queuetest.(*suite).setup: t.Fatal(err) #2
PlantedRow 2 | queuetest.(*suite).setup: t.Fatal(err) #2
PlantedRow 3 | queuetest.(*suite).setup: t.Fatal(err) #2
PlantedRow 4 | queuetest.(*suite).setup: t.Fatal(err) #2
PlantedRow 5 | queuetest.(*suite).setup: t.Fatal(err) #2
PlantedRow 6 | queuetest.(*suite).setup: t.Fatal(err) #2
PlantedRow 7 | queuetest.(*suite).setup: t.Fatal(err) #2
PlantedRow 8 | queuetest.(*suite).setup: t.Fatal(err) #2
PlantedRow 9 | queuetest.(*suite).testPlantedRow: t.Fatal(err)
PlantedRow 10 | queuetest.push: t.Fatal(err)
PlantedRow 11 | queuetest.push: t.Fatal(err)
PlantedRow 12 | queuetest.push: t.Fatal(err)
PlantedRow 13 | queuetest.(*suite).testPlantedRow: t.Errorf("Work = %d, %v, ran %d; want 2, the cap named, 1", n, err, ran)
PlantedRow 14 | queuetest.(*suite).testPlantedRow: t.Errorf("rows = %+v, want the planted job failed", rs)
PlantedRow 15 | queuetest.(*suite).testPlantedRow: t.Errorf("Work = %d, %v, ran %d; want 2, the cap named, 1", n, err, ran)
PlantedRow 16 | queuetest.(*suite).testPlantedRow: t.Errorf("rows = %+v, want the planted job failed", rs)
PlantedRow 17 | -
PlantedRow 18 | queuetest.rows: t.Fatal(err)
PushNoTable 1 | queuetest.(*suite).setup: t.Fatal(err) #2
PushNoTable 2 | queuetest.(*suite).setup: t.Fatal(err) #2
PushNoTable 3 | queuetest.(*suite).setup: t.Fatal(err) #2
PushNoTable 4 | queuetest.(*suite).setup: t.Fatal(err) #2
PushNoTable 5 | queuetest.(*suite).setup: t.Fatal(err) #2
PushNoTable 6 | queuetest.(*suite).setup: t.Fatal(err) #2
PushNoTable 7 | queuetest.(*suite).setup: t.Fatal(err) #2
PushNoTable 8 | queuetest.(*suite).setup: t.Fatal(err) #2
PushNoTable 9 | queuetest.rename: t.Fatal(err)
PushNoTable 10 | -
PushWork 1 | queuetest.(*suite).setup: t.Fatal(err) #2
PushWork 2 | queuetest.(*suite).setup: t.Fatal(err) #2
PushWork 3 | queuetest.(*suite).setup: t.Fatal(err) #2
PushWork 4 | queuetest.(*suite).setup: t.Fatal(err) #2
PushWork 5 | queuetest.(*suite).setup: t.Fatal(err) #2
PushWork 6 | queuetest.(*suite).setup: t.Fatal(err) #2
PushWork 7 | queuetest.(*suite).setup: t.Fatal(err) #2
PushWork 8 | queuetest.(*suite).setup: t.Fatal(err) #2
PushWork 9 | queuetest.push: t.Fatal(err)
PushWork 10 | queuetest.push: t.Fatal(err)
PushWork 11 | queuetest.push: t.Fatal(err)
PushWork 12 | queuetest.(*suite).testPushWork: t.Fatalf("Work = %d, %v; ran %v, %d left", n, err, got, len(rows(t, e.d)))
PushWork 13 | queuetest.(*suite).testPushWork: t.Fatalf("Work = %d, %v; ran %v, %d left", n, err, got, len(rows(t, e.d)))
PushWork 14 | queuetest.(*suite).testPushWork: t.Fatalf("Work = %d, %v; ran %v, %d left", n, err, got, len(rows(t, e.d)))
PushWork 15 | queuetest.rows: t.Fatal(err)
PushWork 16 | queuetest.(*suite).testPushWork: t.Fatalf("second Work = %d, %v", n, err)
Queues 1 | queuetest.(*suite).setup: t.Fatal(err) #2
Queues 2 | queuetest.(*suite).setup: t.Fatal(err) #2
Queues 3 | queuetest.(*suite).setup: t.Fatal(err) #2
Queues 4 | queuetest.(*suite).setup: t.Fatal(err) #2
Queues 5 | queuetest.(*suite).setup: t.Fatal(err) #2
Queues 6 | queuetest.(*suite).setup: t.Fatal(err) #2
Queues 7 | queuetest.(*suite).setup: t.Fatal(err) #2
Queues 8 | queuetest.(*suite).setup: t.Fatal(err) #2
Queues 9 | queuetest.push: t.Fatal(err)
Queues 10 | queuetest.push: t.Fatal(err)
Queues 11 | queuetest.push: t.Fatal(err)
Queues 12 | queuetest.(*suite).testQueues: t.Fatal(err)
Queues 13 | queuetest.(*suite).testQueues: t.Fatalf("queues = %v, %v", got, err)
Queues 14 | queuetest.(*suite).testQueues: t.Fatalf("work --queue billing = %v, %d left", err, len(left))
Queues 15 | queuetest.(*suite).testQueues: t.Fatalf("work --queue billing = %v, %d left", err, len(left))
Queues 16 | queuetest.(*suite).testQueues: t.Fatalf("work --queue billing = %v, %d left", err, len(left))
Queues 17 | queuetest.(*suite).testQueues: t.Fatalf("work --queue billing = %v, %d left", err, len(left))
Queues 18 | queuetest.rows: t.Fatal(err)
Queues 19 | queuetest.(*suite).testQueues: t.Fatalf("Work on other = %d, %v", n, err)
Queues 20 | queuetest.(*suite).testQueues: t.Fatalf("Work = %d, %v", n, err)
Queues 21 | queuetest.(*suite).testQueues: t.Fatalf("Work = %d, %v", n, err)
Queues 22 | queuetest.(*suite).testQueues: t.Fatalf("Work = %d, %v", n, err)
Retry 1 | queuetest.(*suite).setup: t.Fatal(err) #2
Retry 2 | queuetest.(*suite).setup: t.Fatal(err) #2
Retry 3 | queuetest.(*suite).setup: t.Fatal(err) #2
Retry 4 | queuetest.(*suite).setup: t.Fatal(err) #2
Retry 5 | queuetest.(*suite).setup: t.Fatal(err) #2
Retry 6 | queuetest.(*suite).setup: t.Fatal(err) #2
Retry 7 | queuetest.(*suite).setup: t.Fatal(err) #2
Retry 8 | queuetest.(*suite).setup: t.Fatal(err) #2
Retry 9 | queuetest.push: t.Fatal(err)
Retry 10 | queuetest.push: t.Fatal(err)
Retry 11 | queuetest.push: t.Fatal(err)
Retry 12 | queuetest.(*suite).testRetry: t.Fatalf("Work = %d, %v", n, err)
Retry 13 | queuetest.(*suite).testRetry: t.Fatalf("row = %+v", r)
Retry 14 | -
Retry 15 | queuetest.rows: t.Fatal(err)
Retry 16 | queuetest.dueIn: t.Fatalf("dueIn = %v, %v", s, err)
Retry 17 | queuetest.makeDue: t.Fatal(err)
Retry 18 | queuetest.(*suite).testRetry: t.Fatal(err)
Retry 19 | queuetest.(*suite).testRetry: t.Fatalf("row = %+v", r) #2
Retry 20 | -
Retry 21 | queuetest.rows: t.Fatal(err)
Retry 22 | queuetest.(*suite).testRetry: t.Fatal(err) #2
Retry 23 | queuetest.(*suite).testRetry: t.Fatal(err) #2
Retry 24 | queuetest.rows: t.Fatal(err)
Retry 25 | queuetest.(*suite).testRetry: t.Fatalf("Work after retry = %d, %v", n, err)
Retry 26 | queuetest.(*suite).testRetry: t.Fatalf("Work after retry = %d, %v", n, err)
Retry 27 | queuetest.(*suite).testRetry: t.Fatalf("Work after retry = %d, %v", n, err)
Retry 28 | queuetest.rows: t.Fatal(err)
Rollback 1 | queuetest.(*suite).setup: t.Fatal(err) #2
Rollback 2 | queuetest.(*suite).setup: t.Fatal(err) #2
Rollback 3 | queuetest.(*suite).setup: t.Fatal(err) #2
Rollback 4 | queuetest.(*suite).setup: t.Fatal(err) #2
Rollback 5 | queuetest.(*suite).setup: t.Fatal(err) #2
Rollback 6 | queuetest.(*suite).setup: t.Fatal(err) #2
Rollback 7 | queuetest.(*suite).setup: t.Fatal(err) #2
Rollback 8 | queuetest.(*suite).setup: t.Fatal(err) #2
Rollback 9 | queuetest.(*suite).testRollback: t.Fatal(err)
Rollback 10 | queuetest.(*suite).testRollback: t.Fatal(err)
Rollback 11 | -
Rollback 12 | queuetest.(*suite).testRollback: t.Fatalf("Work = %d, %v", n, err)
Rollback 13 | queuetest.rows: t.Fatal(err)
Shutdown 1 | queuetest.(*suite).setup: t.Fatal(err) #2
Shutdown 2 | queuetest.(*suite).setup: t.Fatal(err) #2
Shutdown 3 | queuetest.(*suite).setup: t.Fatal(err) #2
Shutdown 4 | queuetest.(*suite).setup: t.Fatal(err) #2
Shutdown 5 | queuetest.(*suite).setup: t.Fatal(err) #2
Shutdown 6 | queuetest.(*suite).setup: t.Fatal(err) #2
Shutdown 7 | queuetest.(*suite).setup: t.Fatal(err) #2
Shutdown 8 | queuetest.(*suite).setup: t.Fatal(err) #2
Shutdown 9 | queuetest.push: t.Fatal(err)
Shutdown 10 | queuetest.push: t.Fatal(err)
Shutdown 11 | queuetest.push: t.Fatal(err)
Shutdown 12 | queuetest.(*suite).testShutdown.func1: t.Fatalf("Close = %v after %v", err, time.Since(start))
Shutdown 13 | queuetest.(*suite).testShutdown.func1: t.Fatalf("Close = %v after %v", err, time.Since(start))
Shutdown 14 | queuetest.rows: t.Fatal(err)
Shutdown 15 | queuetest.(*suite).setup: t.Fatal(err) #2
Shutdown 16 | queuetest.(*suite).setup: t.Fatal(err) #2
Shutdown 17 | queuetest.(*suite).setup: t.Fatal(err) #2
Shutdown 18 | queuetest.(*suite).setup: t.Fatal(err) #2
Shutdown 19 | queuetest.(*suite).setup: t.Fatal(err) #2
Shutdown 20 | queuetest.(*suite).setup: t.Fatal(err) #2
Shutdown 21 | queuetest.(*suite).setup: t.Fatal(err) #2
Shutdown 22 | queuetest.(*suite).setup: t.Fatal(err) #2
Shutdown 23 | queuetest.push: t.Fatal(err)
Shutdown 24 | queuetest.push: t.Fatal(err)
Shutdown 25 | queuetest.push: t.Fatal(err)
Shutdown 26 | queuetest.(*suite).testShutdown.func1: t.Fatalf("Close took %v", took)
Shutdown 27 | queuetest.(*suite).testShutdown.func1: t.Fatalf("row = %+v", r)
Shutdown 28 | queuetest.rows: t.Fatal(err)
Shutdown 29 | queuetest.(*suite).setup: t.Fatal(err) #2
Shutdown 30 | queuetest.(*suite).setup: t.Fatal(err) #2
Shutdown 31 | queuetest.(*suite).setup: t.Fatal(err) #2
Shutdown 32 | queuetest.(*suite).setup: t.Fatal(err) #2
Shutdown 33 | queuetest.(*suite).setup: t.Fatal(err) #2
Shutdown 34 | queuetest.(*suite).setup: t.Fatal(err) #2
Shutdown 35 | queuetest.(*suite).setup: t.Fatal(err) #2
Shutdown 36 | queuetest.(*suite).setup: t.Fatal(err) #2
Shutdown 37 | queuetest.push: t.Fatal(err)
Shutdown 38 | queuetest.push: t.Fatal(err)
Shutdown 39 | queuetest.push: t.Fatal(err)
Shutdown 40 | queuetest.(*suite).testShutdown.func1: t.Fatalf("Close took %v", took) #2
Shutdown 41 | -
StartTwice 1 | queuetest.(*suite).setup: t.Fatal(err) #2
StartTwice 2 | queuetest.(*suite).setup: t.Fatal(err) #2
StartTwice 3 | queuetest.(*suite).setup: t.Fatal(err) #2
StartTwice 4 | queuetest.(*suite).setup: t.Fatal(err) #2
StartTwice 5 | queuetest.(*suite).setup: t.Fatal(err) #2
StartTwice 6 | queuetest.(*suite).setup: t.Fatal(err) #2
StartTwice 7 | queuetest.(*suite).setup: t.Fatal(err) #2
StartTwice 8 | queuetest.(*suite).setup: t.Fatal(err) #2
Stop 1 | queuetest.(*suite).setup: t.Fatal(err) #2
Stop 2 | queuetest.(*suite).setup: t.Fatal(err) #2
Stop 3 | queuetest.(*suite).setup: t.Fatal(err) #2
Stop 4 | queuetest.(*suite).setup: t.Fatal(err) #2
Stop 5 | queuetest.(*suite).setup: t.Fatal(err) #2
Stop 6 | queuetest.(*suite).setup: t.Fatal(err) #2
Stop 7 | queuetest.(*suite).setup: t.Fatal(err) #2
Stop 8 | queuetest.(*suite).setup: t.Fatal(err) #2
Stop 9 | queuetest.push: t.Fatal(err)
Stop 10 | queuetest.push: t.Fatal(err)
Stop 11 | queuetest.push: t.Fatal(err)
Stop 12 | queuetest.(*suite).testStop.func1: t.Fatalf("%d ran after Start's context ended", ran.Load())
Stop 13 | queuetest.push: t.Fatal(err)
Stop 14 | queuetest.push: t.Fatal(err)
Stop 15 | queuetest.push: t.Fatal(err)
Stop 16 | -
StopJob 1 | queuetest.(*suite).migrated: t.Fatal(err)
StopJob 2 | queuetest.(*suite).migrated: t.Fatal(err)
StopJob 3 | queuetest.(*suite).migrated: t.Fatal(err)
StopJob 4 | queuetest.(*suite).migrated: t.Fatal(err)
StopJob 5 | queuetest.(*suite).migrated: t.Fatal(err)
StopJob 6 | queuetest.(*suite).migrated: t.Fatal(err)
StopJob 7 | queuetest.(*suite).migrated: t.Fatal(err)
StopJob 8 | queuetest.(*suite).migrated: t.Fatal(err)
StopJob 9 | queuetest.stopJob: t.Fatal(err) #3
StopJob 10 | queuetest.stopJob: t.Fatal(err) #3
StopJob 11 | queuetest.stopJob: t.Fatalf("Work = %d, %v; runs %v", n, err, runs)
StopJob 12 | queuetest.stopJob: t.Fatalf("Failed = %+v, %v", recs, err)
StopJob 13 | queuetest.stopJob: t.Fatalf("Work = %d, %v; runs %v", n, err, runs)
StopJob 14 | queuetest.stopJob: t.Fatalf("Failed = %+v, %v", recs, err)
StopJob 15 | -
StopJob 16 | queuetest.stopJob: t.Fatalf("Failed = %+v, %v", recs, err)
StopJob 17 | queuetest.stopJob: t.Fatalf("Counts = %+v, %v", cs, err)
StopJob 18 | queuetest.stopJob: t.Fatalf("Revive = %d, %v", got, err)
StopJob 19 | queuetest.stopJob: t.Fatalf("Work after retry = %d, %v; runs %v", n, err, runs)
StopJob 20 | queuetest.stopJob: t.Fatalf("Work after retry = %d, %v; runs %v", n, err, runs)
StopJob 21 | queuetest.stopJob: t.Fatalf("Work after retry = %d, %v; runs %v", n, err, runs)
Stopped 1 | queuetest.(*suite).setup: t.Fatal(err) #2
Stopped 2 | queuetest.(*suite).setup: t.Fatal(err) #2
Stopped 3 | queuetest.(*suite).setup: t.Fatal(err) #2
Stopped 4 | queuetest.(*suite).setup: t.Fatal(err) #2
Stopped 5 | queuetest.(*suite).setup: t.Fatal(err) #2
Stopped 6 | queuetest.(*suite).setup: t.Fatal(err) #2
Stopped 7 | queuetest.(*suite).setup: t.Fatal(err) #2
Stopped 8 | queuetest.(*suite).setup: t.Fatal(err) #2
Stopped 9 | queuetest.push: t.Fatal(err)
Stopped 10 | queuetest.push: t.Fatal(err)
Stopped 11 | queuetest.push: t.Fatal(err)
Stopped 12 | queuetest.(*suite).testStopped: t.Fatal(err)
Stopped 13 | queuetest.makeDue: t.Fatal(err)
Stopped 14 | queuetest.(*suite).testStopped: t.Fatal(err) #2
Stopped 15 | queuetest.(*suite).testStopped: t.Fatalf("row = %+v", r)
Stopped 16 | -
Stopped 17 | queuetest.rows: t.Fatal(err)
TableClash 1 | queuetest.(*suite).testTableClash: t.Fatal(err)
TableClash 2 | queuetest.(*suite).testTableClash: t.Fatalf("queue table on the app's jobs table = %v", err)
TableClash 3 | -
TableClash 4 | queuetest.(*suite).setup: t.Fatal(err) #2
TableClash 5 | queuetest.(*suite).setup: t.Fatal(err) #2
TableClash 6 | queuetest.(*suite).setup: t.Fatal(err) #2
TableClash 7 | queuetest.(*suite).setup: t.Fatal(err) #2
TableClash 8 | queuetest.(*suite).setup: t.Fatal(err) #2
TableClash 9 | queuetest.(*suite).setup: t.Fatal(err) #2
TableClash 10 | queuetest.(*suite).setup: t.Fatal(err) #2
TableClash 11 | queuetest.(*suite).setup: t.Fatal(err) #2
TableClash 12 | -
TableClash 13 | queuetest.(*suite).testTableClash: t.Fatalf("queue table = %v", err)
TableClash 14 | -
Timeout 1 | queuetest.(*suite).setup: t.Fatal(err) #2
Timeout 2 | queuetest.(*suite).setup: t.Fatal(err) #2
Timeout 3 | queuetest.(*suite).setup: t.Fatal(err) #2
Timeout 4 | queuetest.(*suite).setup: t.Fatal(err) #2
Timeout 5 | queuetest.(*suite).setup: t.Fatal(err) #2
Timeout 6 | queuetest.(*suite).setup: t.Fatal(err) #2
Timeout 7 | queuetest.(*suite).setup: t.Fatal(err) #2
Timeout 8 | queuetest.(*suite).setup: t.Fatal(err) #2
Timeout 9 | queuetest.push: t.Fatal(err)
Timeout 10 | queuetest.push: t.Fatal(err)
Timeout 11 | queuetest.push: t.Fatal(err)
Timeout 12 | queuetest.(*suite).testTimeout: t.Fatal(err)
Timeout 13 | -
Timeout 14 | -
Trace 1 | queuetest.(*suite).testTrace: t.Fatal(err)
Trace 2 | queuetest.(*suite).testTrace: t.Fatal(err)
Trace 3 | queuetest.(*suite).testTrace: t.Fatal(err)
Trace 4 | queuetest.(*suite).testTrace: t.Fatal(err)
Trace 5 | queuetest.(*suite).testTrace: t.Fatal(err)
Trace 6 | queuetest.(*suite).testTrace: t.Fatal(err)
Trace 7 | queuetest.(*suite).testTrace: t.Fatal(err)
Trace 8 | queuetest.(*suite).testTrace: t.Fatal(err)
Trace 9 | queuetest.(*suite).testTrace: t.Fatal(err) #4
Trace 10 | queuetest.(*suite).testTrace: t.Fatal(err) #5
Trace 11 | queuetest.(*suite).testTrace: t.Fatal(err) #5
Trace 12 | queuetest.(*suite).testTrace: t.Fatal(err) #5
Trace 13 | queuetest.(*suite).testTrace: t.Fatal(err) #5
Workers 1 | queuetest.(*suite).setup: t.Fatal(err) #2
Workers 2 | queuetest.(*suite).setup: t.Fatal(err) #2
Workers 3 | queuetest.(*suite).setup: t.Fatal(err) #2
Workers 4 | queuetest.(*suite).setup: t.Fatal(err) #2
Workers 5 | queuetest.(*suite).setup: t.Fatal(err) #2
Workers 6 | queuetest.(*suite).setup: t.Fatal(err) #2
Workers 7 | queuetest.(*suite).setup: t.Fatal(err) #2
Workers 8 | queuetest.(*suite).setup: t.Fatal(err) #2
Workers 9 | queuetest.push: t.Fatal(err)
Workers 10 | queuetest.push: t.Fatal(err)
Workers 11 | queuetest.push: t.Fatal(err)
Workers 12 | queuetest.push: t.Fatal(err)
Workers 13 | queuetest.push: t.Fatal(err)
Workers 14 | queuetest.(*suite).testWorkers.func1: t.Fatalf("%d ran at once, want 2", ran.Load())
Workers 15 | queuetest.(*suite).testWorkers.func1: t.Fatalf("Close = %v, %d left", err, len(rows(t, e.d)))
Workers 16 | queuetest.(*suite).testWorkers.func1: t.Fatalf("%d ran, want 3", ran.Load())
Workers 17 | queuetest.(*suite).testWorkers.func1: t.Fatalf("Close = %v, %d left", err, len(rows(t, e.d)))
Workers 18 | -
Workers 19 | queuetest.(*suite).testWorkers.func1: t.Fatalf("Close = %v, %d left", err, len(rows(t, e.d)))
Workers 20 | queuetest.rows: t.Fatal(err)
`
