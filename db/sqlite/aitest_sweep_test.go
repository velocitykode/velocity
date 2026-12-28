package sqlite_test

// approvalSweep is the recorded first check per fault index; refresh it with go test -run ApprovalSuiteNotices -update-sweep.
const approvalSweep = `
Decisions 1 | -
Decisions 2 | aitest.newRig: t.Fatal(err) #2
Decisions 3 | aitest.newRig: t.Fatal(err) #2
Decisions 4 | aitest.newRig: t.Fatal(err) #2
Decisions 5 | aitest.newRig: t.Fatal(err) #2
Decisions 6 | aitest.newRig: t.Fatal(err) #2
Decisions 7 | aitest.newRig: t.Fatal(err) #2
Decisions 8 | aitest.newRig: t.Fatal(err) #2
Decisions 9 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Decisions 10 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Decisions 11 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Decisions 12 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Decisions 13 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Decisions 14 | aitest.testDecisions: t.Fatalf("decisions %v = %v", ds, err)
Decisions 15 | aitest.testDecisions: t.Fatalf("decisions %v = %v", ds, err)
Decisions 16 | aitest.testDecisions: t.Fatalf("decisions %v = %v", ds, err)
Decisions 17 | aitest.testDecisions: t.Fatalf("decisions %v = %v", ds, err)
Decisions 18 | aitest.(*rig).state: t.Fatal(err)
Deny 1 | -
Deny 2 | aitest.newRig: t.Fatal(err) #2
Deny 3 | aitest.newRig: t.Fatal(err) #2
Deny 4 | aitest.newRig: t.Fatal(err) #2
Deny 5 | aitest.newRig: t.Fatal(err) #2
Deny 6 | aitest.newRig: t.Fatal(err) #2
Deny 7 | aitest.newRig: t.Fatal(err) #2
Deny 8 | aitest.newRig: t.Fatal(err) #2
Deny 9 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Deny 10 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Deny 11 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Deny 12 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Deny 13 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Deny 14 | aitest.testDeny: t.Fatalf("denied = %+v, %v", res2, err)
Deny 15 | aitest.testDeny: t.Fatalf("denied = %+v, %v", res2, err)
Deny 16 | aitest.testDeny: t.Fatalf("denied = %+v, %v", res2, err)
Deny 17 | aitest.testDeny: t.Fatalf("denied = %+v, %v", res2, err)
Deny 18 | -
Deny 19 | aitest.testDeny: t.Fatalf("outcomes = %v", p.Outcomes)
Doubt 1 | -
Doubt 2 | aitest.newRig: t.Fatal(err) #2
Doubt 3 | aitest.newRig: t.Fatal(err) #2
Doubt 4 | aitest.newRig: t.Fatal(err) #2
Doubt 5 | aitest.newRig: t.Fatal(err) #2
Doubt 6 | aitest.newRig: t.Fatal(err) #2
Doubt 7 | aitest.newRig: t.Fatal(err) #2
Doubt 8 | aitest.newRig: t.Fatal(err) #2
Doubt 9 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Doubt 10 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Doubt 11 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Doubt 12 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Doubt 13 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Doubt 14 | aitest.refuse: t.Fatal(err) #4
Doubt 15 | aitest.testDoubt: t.Fatalf("lost save = %v, runs %d", err, r.runs.Load())
Doubt 16 | aitest.testDoubt: t.Fatalf("lost save = %v, runs %d", err, r.runs.Load())
Doubt 17 | aitest.testDoubt: t.Fatalf("lost save = %v, runs %d", err, r.runs.Load())
Doubt 18 | -
Doubt 19 | aitest.testDoubt: t.Fatal(err)
Doubt 20 | aitest.testDoubt: t.Fatalf("in doubt = %v", err)
Doubt 21 | aitest.testDoubt: t.Fatalf("too soon = %v", err)
Doubt 22 | aitest.testDoubt: t.Fatalf("wrong answers %v = %v", wrong, err)
Doubt 23 | aitest.testDoubt: t.Fatalf("wrong answers %v = %v", wrong, err)
Doubt 24 | aitest.testDoubt: t.Fatal(err) #2
Doubt 25 | aitest.testDoubt: t.Fatal(err) #2
Doubt 26 | aitest.testDoubt: t.Fatalf("settle twice = %v", err)
Doubt 27 | aitest.testDoubt: t.Fatal(err) #3
Doubt 28 | aitest.testDoubt: t.Fatal(err) #3
Doubt 29 | aitest.testDoubt: t.Fatal(err) #3
Doubt 30 | aitest.testDoubt: t.Fatal(err) #3
Doubt 31 | aitest.testDoubt: t.Fatal(err) #3
Doubt 32 | -
FailedAfter 1 | -
FailedAfter 2 | aitest.newRig: t.Fatal(err) #2
FailedAfter 3 | aitest.newRig: t.Fatal(err) #2
FailedAfter 4 | aitest.newRig: t.Fatal(err) #2
FailedAfter 5 | aitest.newRig: t.Fatal(err) #2
FailedAfter 6 | aitest.newRig: t.Fatal(err) #2
FailedAfter 7 | aitest.newRig: t.Fatal(err) #2
FailedAfter 8 | aitest.newRig: t.Fatal(err) #2
FailedAfter 9 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
FailedAfter 10 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
FailedAfter 11 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
FailedAfter 12 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
FailedAfter 13 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
FailedAfter 14 | aitest.testFailedAfter: t.Fatalf("failed after = %v", err)
FailedAfter 15 | aitest.testFailedAfter: t.Fatalf("failed after = %v", err)
FailedAfter 16 | aitest.testFailedAfter: t.Fatalf("failed after = %v", err)
FailedAfter 17 | aitest.testFailedAfter: t.Fatalf("failed after = %v", err)
FailedAfter 18 | aitest.testFailedAfter: t.Fatalf("failed after = %v", err)
FailedAfter 19 | aitest.(*rig).state: t.Fatal(err)
FailedAfter 20 | aitest.testFailedAfter: t.Fatalf("decisions again = %v", err)
FailedAfter 21 | aitest.testFailedAfter: t.Fatalf("goes on = %+v, %v, runs %d", res2, err, r.runs.Load())
FailedAfter 22 | aitest.testFailedAfter: t.Fatalf("goes on = %+v, %v, runs %d", res2, err, r.runs.Load())
FailedAfter 23 | aitest.testFailedAfter: t.Fatalf("goes on = %+v, %v, runs %d", res2, err, r.runs.Load())
FailedAfter 24 | aitest.testFailedAfter: t.Fatalf("goes on = %+v, %v, runs %d", res2, err, r.runs.Load())
FailedAfter 25 | aitest.(*rig).state: t.Fatal(err)
Gate 1 | -
Gate 2 | aitest.newRig: t.Fatal(err) #2
Gate 3 | aitest.newRig: t.Fatal(err) #2
Gate 4 | aitest.newRig: t.Fatal(err) #2
Gate 5 | aitest.newRig: t.Fatal(err) #2
Gate 6 | aitest.newRig: t.Fatal(err) #2
Gate 7 | aitest.newRig: t.Fatal(err) #2
Gate 8 | aitest.newRig: t.Fatal(err) #2
Gate 9 | aitest.testGate: t.Fatalf("not gated = %+v, %v", res, err)
LapsedFailed 1 | -
LapsedFailed 2 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 3 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 4 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 5 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 6 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 7 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 8 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 9 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LapsedFailed 10 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LapsedFailed 11 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LapsedFailed 12 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LapsedFailed 13 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LapsedFailed 14 | aitest.testLapsedFailed: t.Fatalf("ended calls = %v", err)
LapsedFailed 15 | aitest.testLapsedFailed: t.Fatalf("ended calls = %v", err)
LapsedFailed 16 | aitest.testLapsedFailed: t.Fatalf("ended calls = %v", err)
LapsedFailed 17 | aitest.testLapsedFailed: t.Fatalf("ended calls = %v", err)
LapsedFailed 18 | aitest.testLapsedFailed: t.Fatalf("ended calls = %v", err)
LapsedFailed 19 | aitest.testLapsedFailed: t.Fatalf("ended calls = %v", err)
LapsedFailed 20 | aitest.testLapsedFailed: t.Fatalf("ended calls = %v", err)
LapsedFailed 21 | aitest.testLapsedFailed: t.Fatalf("ended calls = %v", err)
LapsedFailed 22 | -
LapsedFailed 23 | -
LapsedFailed 24 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 25 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 26 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 27 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 28 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 29 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 30 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 31 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LapsedFailed 32 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LapsedFailed 33 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LapsedFailed 34 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LapsedFailed 35 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LapsedFailed 36 | aitest.setBody: t.Fatal(err)
LapsedFailed 37 | aitest.testLapsedFailed: t.Fatalf("lapsed failed = %v", err)
LostSave 1 | -
LostSave 2 | aitest.newRig: t.Fatal(err) #2
LostSave 3 | aitest.newRig: t.Fatal(err) #2
LostSave 4 | aitest.newRig: t.Fatal(err) #2
LostSave 5 | aitest.newRig: t.Fatal(err) #2
LostSave 6 | aitest.newRig: t.Fatal(err) #2
LostSave 7 | aitest.newRig: t.Fatal(err) #2
LostSave 8 | aitest.newRig: t.Fatal(err) #2
LostSave 9 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LostSave 10 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LostSave 11 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LostSave 12 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LostSave 13 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LostSave 14 | aitest.testLostSave: t.Fatalf("lost save = %v, state %s", err, r.state(t, res.Pause.ID))
LostSave 15 | aitest.testLostSave: t.Fatalf("lost save = %v, state %s", err, r.state(t, res.Pause.ID))
LostSave 16 | -
LostSave 17 | aitest.testLostSave: t.Fatalf("lost save = %v, state %s", err, r.state(t, res.Pause.ID))
LostSave 18 | -
LostSave 19 | aitest.(*rig).state: t.Fatal(err)
NotYours 1 | -
NotYours 2 | aitest.newRig: t.Fatal(err) #2
NotYours 3 | aitest.newRig: t.Fatal(err) #2
NotYours 4 | aitest.newRig: t.Fatal(err) #2
NotYours 5 | aitest.newRig: t.Fatal(err) #2
NotYours 6 | aitest.newRig: t.Fatal(err) #2
NotYours 7 | aitest.newRig: t.Fatal(err) #2
NotYours 8 | aitest.newRig: t.Fatal(err) #2
NotYours 9 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
NotYours 10 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
NotYours 11 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
NotYours 12 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
NotYours 13 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
NotYours 14 | aitest.testNotYours: t.Fatalf("agent %+v = %v", a, err)
NotYours 15 | aitest.testNotYours: t.Fatalf("agent %+v = %v", a, err)
NotYours 16 | aitest.testNotYours: t.Fatalf("unknown = %v", err)
NotYours 17 | aitest.testNotYours: t.Fatalf("lapsed = %v", err)
PauseAgain 1 | -
PauseAgain 2 | aitest.newRig: t.Fatal(err) #2
PauseAgain 3 | aitest.newRig: t.Fatal(err) #2
PauseAgain 4 | aitest.newRig: t.Fatal(err) #2
PauseAgain 5 | aitest.newRig: t.Fatal(err) #2
PauseAgain 6 | aitest.newRig: t.Fatal(err) #2
PauseAgain 7 | aitest.newRig: t.Fatal(err) #2
PauseAgain 8 | aitest.newRig: t.Fatal(err) #2
PauseAgain 9 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
PauseAgain 10 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
PauseAgain 11 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
PauseAgain 12 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
PauseAgain 13 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
PauseAgain 14 | aitest.testPauseAgain: t.Fatalf("again = %+v, %v", res2, err)
PauseAgain 15 | aitest.testPauseAgain: t.Fatalf("again = %+v, %v", res2, err)
PauseAgain 16 | aitest.testPauseAgain: t.Fatalf("again = %+v, %v", res2, err)
PauseAgain 17 | aitest.testPauseAgain: t.Fatalf("again = %+v, %v", res2, err)
PauseAgain 18 | aitest.testPauseAgain: t.Fatalf("again = %+v, %v", res2, err)
PauseAgain 19 | aitest.testPauseAgain: t.Fatalf("again = %+v, %v", res2, err)
PauseAgain 20 | aitest.testPauseAgain: t.Fatalf("again = %+v, %v", res2, err)
PauseAgain 21 | aitest.testPauseAgain: t.Fatalf("again = %+v, %v", res2, err)
PauseAgain 22 | aitest.testPauseAgain: t.Fatalf("again = %+v, %v", res2, err)
PauseAgain 23 | aitest.(*rig).state: t.Fatal(err)
PauseAgain 24 | aitest.(*rig).state: t.Fatal(err)
PauseResume 1 | -
PauseResume 2 | aitest.newRig: t.Fatal(err) #2
PauseResume 3 | aitest.newRig: t.Fatal(err) #2
PauseResume 4 | aitest.newRig: t.Fatal(err) #2
PauseResume 5 | aitest.newRig: t.Fatal(err) #2
PauseResume 6 | aitest.newRig: t.Fatal(err) #2
PauseResume 7 | aitest.newRig: t.Fatal(err) #2
PauseResume 8 | aitest.newRig: t.Fatal(err) #2
PauseResume 9 | aitest.testPauseResume: t.Fatalf("paused = %+v, %v", res, err)
PauseResume 10 | aitest.testPauseResume: t.Fatalf("paused = %+v, %v", res, err)
PauseResume 11 | aitest.testPauseResume: t.Fatalf("paused = %+v, %v", res, err)
PauseResume 12 | aitest.testPauseResume: t.Fatalf("paused = %+v, %v", res, err)
PauseResume 13 | aitest.testPauseResume: t.Fatalf("paused = %+v, %v", res, err)
PauseResume 14 | aitest.testPauseResume: t.Fatalf("pause = %+v, %v", p, err)
PauseResume 15 | aitest.testPauseResume: t.Fatalf("resumed = %+v, %v", res2, err)
PauseResume 16 | aitest.testPauseResume: t.Fatalf("resumed = %+v, %v", res2, err)
PauseResume 17 | aitest.testPauseResume: t.Fatalf("resumed = %+v, %v", res2, err)
PauseResume 18 | aitest.testPauseResume: t.Fatalf("resumed = %+v, %v", res2, err)
PauseResume 19 | aitest.testPauseResume: t.Fatalf("resumed = %+v, %v", res2, err)
PauseResume 20 | aitest.testPauseResume: t.Fatalf("resumed finished = %+v", f)
PauseResume 21 | aitest.(*rig).state: t.Fatal(err)
PauseResume 22 | aitest.testPauseResume: t.Fatalf("second = %v", err)
Race 1 | -
Race 2 | aitest.newRig: t.Fatal(err) #2
Race 3 | aitest.newRig: t.Fatal(err) #2
Race 4 | aitest.newRig: t.Fatal(err) #2
Race 5 | aitest.newRig: t.Fatal(err) #2
Race 6 | aitest.newRig: t.Fatal(err) #2
Race 7 | aitest.newRig: t.Fatal(err) #2
Race 8 | aitest.newRig: t.Fatal(err) #2
Race 9 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Race 10 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Race 11 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Race 12 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Race 13 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Race * | aitest.testRace: t.Fatalf("runs %d, errs %v", r.runs.Load(), errs) || aitest.testRace: t.Fatalf("loser = %v", err) || -
StoreFails 1 | -
StoreFails 2 | aitest.newRig: t.Fatal(err) #2
StoreFails 3 | aitest.newRig: t.Fatal(err) #2
StoreFails 4 | aitest.newRig: t.Fatal(err) #2
StoreFails 5 | aitest.newRig: t.Fatal(err) #2
StoreFails 6 | aitest.newRig: t.Fatal(err) #2
StoreFails 7 | aitest.newRig: t.Fatal(err) #2
StoreFails 8 | aitest.newRig: t.Fatal(err) #2
StoreFails 9 | aitest.refuse: t.Fatal(err) #4
StoreFails 10 | -
StoreFails 11 | -
StoreFails 12 | -
StoreFails 13 | -
StoreFails 14 | -
StoreFails 15 | -
StoreFails 16 | aitest.newRig: t.Fatal(err) #2
StoreFails 17 | aitest.newRig: t.Fatal(err) #2
StoreFails 18 | aitest.newRig: t.Fatal(err) #2
StoreFails 19 | aitest.newRig: t.Fatal(err) #2
StoreFails 20 | aitest.newRig: t.Fatal(err) #2
StoreFails 21 | aitest.newRig: t.Fatal(err) #2
StoreFails 22 | aitest.newRig: t.Fatal(err) #2
StoreFails 23 | aitest.testStoreFails.func3: t.Fatal(err)
StoreFails 24 | aitest.refuse: t.Fatal(err) #4
StoreFails 25 | -
StoreFails 26 | -
StoreFails 27 | -
StoreFails 28 | -
StoreFails 29 | -
StoreFails 30 | aitest.newRig: t.Fatal(err) #2
StoreFails 31 | aitest.newRig: t.Fatal(err) #2
StoreFails 32 | aitest.newRig: t.Fatal(err) #2
StoreFails 33 | aitest.newRig: t.Fatal(err) #2
StoreFails 34 | aitest.newRig: t.Fatal(err) #2
StoreFails 35 | aitest.newRig: t.Fatal(err) #2
StoreFails 36 | aitest.newRig: t.Fatal(err) #2
StoreFails 37 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 38 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 39 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 40 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 41 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 42 | aitest.refuse: t.Fatal(err) #4
StoreFails 43 | -
StoreFails 44 | -
StoreFails 45 | -
StoreFails 46 | aitest.newRig: t.Fatal(err) #2
StoreFails 47 | aitest.newRig: t.Fatal(err) #2
StoreFails 48 | aitest.newRig: t.Fatal(err) #2
StoreFails 49 | aitest.newRig: t.Fatal(err) #2
StoreFails 50 | aitest.newRig: t.Fatal(err) #2
StoreFails 51 | aitest.newRig: t.Fatal(err) #2
StoreFails 52 | aitest.newRig: t.Fatal(err) #2
StoreFails 53 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 54 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 55 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 56 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 57 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 58 | aitest.refuse: t.Fatal(err) #4
StoreFails 59 | -
StoreFails 60 | -
StoreFails 61 | -
StoreFails 62 | -
StoreFails 63 | aitest.newRig: t.Fatal(err) #2
StoreFails 64 | aitest.newRig: t.Fatal(err) #2
StoreFails 65 | aitest.newRig: t.Fatal(err) #2
StoreFails 66 | aitest.newRig: t.Fatal(err) #2
StoreFails 67 | aitest.newRig: t.Fatal(err) #2
StoreFails 68 | aitest.newRig: t.Fatal(err) #2
StoreFails 69 | aitest.newRig: t.Fatal(err) #2
StoreFails 70 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 71 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 72 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 73 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 74 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 75 | aitest.refuse: t.Fatal(err) #4
StoreFails 76 | aitest.testStoreFails.func6: t.Fatalf("lost claim = %v", err)
StoreFails 77 | aitest.testStoreFails.func6: t.Fatalf("lost claim = %v", err)
StoreFails 78 | aitest.testStoreFails.func6: t.Fatalf("unknown = %v", err)
StoreFails 79 | -
StoreFails 80 | aitest.newRig: t.Fatal(err) #2
StoreFails 81 | aitest.newRig: t.Fatal(err) #2
StoreFails 82 | aitest.newRig: t.Fatal(err) #2
StoreFails 83 | aitest.newRig: t.Fatal(err) #2
StoreFails 84 | aitest.newRig: t.Fatal(err) #2
StoreFails 85 | aitest.newRig: t.Fatal(err) #2
StoreFails 86 | aitest.newRig: t.Fatal(err) #2
StoreFails 87 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 88 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 89 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 90 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 91 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 92 | aitest.setBody: t.Fatal(err)
StoreFails 93 | aitest.refuse: t.Fatal(err) #4
StoreFails 94 | aitest.testStoreFails.func7: t.Fatalf("lost settle = %v", err)
StoreFails 95 | aitest.testStoreFails.func7: t.Fatalf("lost settle = %v", err)
StoreFails 96 | -
StoreFails 97 | aitest.newRig: t.Fatal(err) #2
StoreFails 98 | aitest.newRig: t.Fatal(err) #2
StoreFails 99 | aitest.newRig: t.Fatal(err) #2
StoreFails 100 | aitest.newRig: t.Fatal(err) #2
StoreFails 101 | aitest.newRig: t.Fatal(err) #2
StoreFails 102 | aitest.newRig: t.Fatal(err) #2
StoreFails 103 | aitest.newRig: t.Fatal(err) #2
StoreFails 104 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 105 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 106 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 107 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 108 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 109 | aitest.refuse: t.Fatal(err) #4
StoreFails 110 | aitest.testStoreFails.func8: t.Fatalf("save = %v", err)
StoreFails 111 | aitest.testStoreFails.func8: t.Fatalf("save = %v", err)
StoreFails 112 | -
StoreFails 113 | -
StoreFails 114 | aitest.(*rig).state: t.Fatal(err)
StoreFails 115 | -
StoreFails 116 | aitest.newRig: t.Fatal(err) #2
StoreFails 117 | aitest.newRig: t.Fatal(err) #2
StoreFails 118 | aitest.newRig: t.Fatal(err) #2
StoreFails 119 | aitest.newRig: t.Fatal(err) #2
StoreFails 120 | aitest.newRig: t.Fatal(err) #2
StoreFails 121 | aitest.newRig: t.Fatal(err) #2
StoreFails 122 | aitest.newRig: t.Fatal(err) #2
StoreFails 123 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 124 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 125 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 126 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 127 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 128 | aitest.setBody: t.Fatal(err)
StoreFails 129 | aitest.refuse: t.Fatal(err) #4
StoreFails 130 | -
StoreFails 131 | -
StoreFails 132 | aitest.testStoreFails.func9: t.Fatalf("unknown = %v", err)
StoreFails 133 | -
StoreFails 134 | aitest.newRig: t.Fatal(err) #2
StoreFails 135 | aitest.newRig: t.Fatal(err) #2
StoreFails 136 | aitest.newRig: t.Fatal(err) #2
StoreFails 137 | aitest.newRig: t.Fatal(err) #2
StoreFails 138 | aitest.newRig: t.Fatal(err) #2
StoreFails 139 | aitest.newRig: t.Fatal(err) #2
StoreFails 140 | aitest.newRig: t.Fatal(err) #2
StoreFails 141 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 142 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 143 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 144 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 145 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 146 | aitest.testStoreFails.func10: t.Fatal(err)
StoreFails 147 | -
StoreFails 148 | aitest.testStoreFails.func10: t.Fatal(err) #2
StoreFails 149 | -
StreamStopped 1 | -
StreamStopped 2 | aitest.newRig: t.Fatal(err) #2
StreamStopped 3 | aitest.newRig: t.Fatal(err) #2
StreamStopped 4 | aitest.newRig: t.Fatal(err) #2
StreamStopped 5 | aitest.newRig: t.Fatal(err) #2
StreamStopped 6 | aitest.newRig: t.Fatal(err) #2
StreamStopped 7 | aitest.newRig: t.Fatal(err) #2
StreamStopped 8 | aitest.newRig: t.Fatal(err) #2
StreamStopped 9 | aitest.testStreamStopped: t.Fatalf("pause = %+v, %v", p, err)
StreamStopped 10 | aitest.testStreamStopped: t.Fatalf("pause = %+v, %v", p, err)
StreamStopped 11 | aitest.testStreamStopped: t.Fatalf("pause = %+v, %v", p, err)
StreamStopped 12 | aitest.testStreamStopped: t.Fatalf("pause = %+v, %v", p, err)
StreamStopped 13 | aitest.testStreamStopped: t.Fatalf("pause = %+v, %v", p, err)
StreamStopped 14 | aitest.testStreamStopped: t.Fatalf("pause = %+v, %v", p, err)
StreamStopped 15 | aitest.testStreamStopped: t.Fatalf("resume = %+v, %v", rs, err)
StreamStopped 16 | aitest.testStreamStopped: t.Fatalf("resume = %+v, %v", rs, err)
StreamStopped 17 | aitest.testStreamStopped: t.Fatalf("resume = %+v, %v", rs, err)
StreamStopped 18 | aitest.testStreamStopped: t.Fatalf("resume = %+v, %v", rs, err)
StreamStopped 19 | -
Table 1 | -
Table 2 | aitest.newRig: t.Fatal(err) #2
Table 3 | aitest.newRig: t.Fatal(err) #2
Table 4 | aitest.newRig: t.Fatal(err) #2
Table 5 | aitest.newRig: t.Fatal(err) #2
Table 6 | aitest.newRig: t.Fatal(err) #2
Table 7 | aitest.newRig: t.Fatal(err) #2
Table 8 | aitest.newRig: t.Fatal(err) #2
Table 9 | -
Table 10 | aitest.testTable: t.Fatal(err)
Table 11 | -
Table 12 | aitest.testTable: t.Fatal(err) #2
Table 13 | aitest.testTable: t.Fatal(err) #3
Table 14 | aitest.testTable: t.Fatalf("clash = %v", err)
Table 15 | -
Trim 1 | -
Trim 2 | aitest.newRig: t.Fatal(err) #2
Trim 3 | aitest.newRig: t.Fatal(err) #2
Trim 4 | aitest.newRig: t.Fatal(err) #2
Trim 5 | aitest.newRig: t.Fatal(err) #2
Trim 6 | aitest.newRig: t.Fatal(err) #2
Trim 7 | aitest.newRig: t.Fatal(err) #2
Trim 8 | aitest.newRig: t.Fatal(err) #2
Trim 9 | aitest.testTrim: t.Fatal(err)
Trim 10 | aitest.testTrim: t.Fatal(err)
Trim 11 | aitest.testTrim: t.Fatal(err)
Trim 12 | aitest.testTrim: t.Fatal(err)
Trim 13 | aitest.testTrim: t.Fatal(err) #2
Trim 14 | aitest.testTrim: t.Fatal(err) #2
Trim 15 | aitest.testTrim: t.Fatal(err) #2
Trim 16 | aitest.testTrim: t.Fatal(err) #2
Trim 17 | aitest.testTrim: t.Fatal(err) #2
Trim 18 | aitest.testTrim: t.Fatalf("left = %+v, %v", rows, err)
Trim 19 | aitest.testTrim: t.Fatalf("no owner = %v", err)
Unknown 1 | -
Unknown 2 | aitest.newRig: t.Fatal(err) #2
Unknown 3 | aitest.newRig: t.Fatal(err) #2
Unknown 4 | aitest.newRig: t.Fatal(err) #2
Unknown 5 | aitest.newRig: t.Fatal(err) #2
Unknown 6 | aitest.newRig: t.Fatal(err) #2
Unknown 7 | aitest.newRig: t.Fatal(err) #2
Unknown 8 | aitest.newRig: t.Fatal(err) #2
Unknown 9 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Unknown 10 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Unknown 11 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Unknown 12 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Unknown 13 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Unknown 14 | aitest.testUnknown: t.Fatalf("unknown = %+v, %v", res2, err)
Unknown 15 | aitest.testUnknown: t.Fatalf("unknown = %+v, %v", res2, err)
Unknown 16 | aitest.testUnknown: t.Fatalf("unknown = %+v, %v", res2, err)
Unknown 17 | aitest.testUnknown: t.Fatalf("unknown = %+v, %v", res2, err)
Unknown 18 | -
Unknown 19 | aitest.testUnknown: t.Fatalf("outcomes = %v", p.Outcomes)
`
