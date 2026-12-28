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
Decisions 9 | aitest.newRig: t.Fatal(err) #2
Decisions 10 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Decisions 11 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Decisions 12 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Decisions 13 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Decisions 14 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Decisions 15 | aitest.testDecisions: t.Fatalf("decisions %v = %v", ds, err)
Decisions 16 | aitest.testDecisions: t.Fatalf("decisions %v = %v", ds, err)
Decisions 17 | aitest.testDecisions: t.Fatalf("decisions %v = %v", ds, err)
Decisions 18 | aitest.testDecisions: t.Fatalf("decisions %v = %v", ds, err)
Decisions 19 | aitest.(*rig).state: t.Fatal(err)
Deny 1 | -
Deny 2 | aitest.newRig: t.Fatal(err) #2
Deny 3 | aitest.newRig: t.Fatal(err) #2
Deny 4 | aitest.newRig: t.Fatal(err) #2
Deny 5 | aitest.newRig: t.Fatal(err) #2
Deny 6 | aitest.newRig: t.Fatal(err) #2
Deny 7 | aitest.newRig: t.Fatal(err) #2
Deny 8 | aitest.newRig: t.Fatal(err) #2
Deny 9 | aitest.newRig: t.Fatal(err) #2
Deny 10 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Deny 11 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Deny 12 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Deny 13 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Deny 14 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Deny 15 | aitest.testDeny: t.Fatalf("denied = %+v, %v", res2, err)
Deny 16 | aitest.testDeny: t.Fatalf("denied = %+v, %v", res2, err)
Deny 17 | aitest.testDeny: t.Fatalf("denied = %+v, %v", res2, err)
Deny 18 | aitest.testDeny: t.Fatalf("denied = %+v, %v", res2, err)
Deny 19 | -
Deny 20 | aitest.testDeny: t.Fatalf("outcomes = %v", p.Outcomes)
Doubt 1 | -
Doubt 2 | aitest.newRig: t.Fatal(err) #2
Doubt 3 | aitest.newRig: t.Fatal(err) #2
Doubt 4 | aitest.newRig: t.Fatal(err) #2
Doubt 5 | aitest.newRig: t.Fatal(err) #2
Doubt 6 | aitest.newRig: t.Fatal(err) #2
Doubt 7 | aitest.newRig: t.Fatal(err) #2
Doubt 8 | aitest.newRig: t.Fatal(err) #2
Doubt 9 | aitest.newRig: t.Fatal(err) #2
Doubt 10 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Doubt 11 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Doubt 12 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Doubt 13 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Doubt 14 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Doubt 15 | aitest.refuse: t.Fatal(err) #4
Doubt 16 | aitest.testDoubt: t.Fatalf("lost save = %v, runs %d", err, r.runs.Load())
Doubt 17 | aitest.testDoubt: t.Fatalf("lost save = %v, runs %d", err, r.runs.Load())
Doubt 18 | aitest.testDoubt: t.Fatalf("lost save = %v, runs %d", err, r.runs.Load())
Doubt 19 | -
Doubt 20 | aitest.testDoubt: t.Fatal(err)
Doubt 21 | aitest.testDoubt: t.Fatalf("in doubt = %v", err)
Doubt 22 | aitest.testDoubt: t.Fatalf("too soon = %v", err)
Doubt 23 | aitest.testDoubt: t.Fatalf("wrong answers %v = %v", wrong, err)
Doubt 24 | aitest.testDoubt: t.Fatalf("wrong answers %v = %v", wrong, err)
Doubt 25 | aitest.testDoubt: t.Fatal(err) #2
Doubt 26 | aitest.testDoubt: t.Fatal(err) #2
Doubt 27 | aitest.testDoubt: t.Fatalf("settle twice = %v", err)
Doubt 28 | aitest.testDoubt: t.Fatal(err) #3
Doubt 29 | aitest.testDoubt: t.Fatal(err) #3
Doubt 30 | aitest.testDoubt: t.Fatal(err) #3
Doubt 31 | aitest.testDoubt: t.Fatal(err) #3
Doubt 32 | aitest.testDoubt: t.Fatal(err) #3
Doubt 33 | -
FailedAfter 1 | -
FailedAfter 2 | aitest.newRig: t.Fatal(err) #2
FailedAfter 3 | aitest.newRig: t.Fatal(err) #2
FailedAfter 4 | aitest.newRig: t.Fatal(err) #2
FailedAfter 5 | aitest.newRig: t.Fatal(err) #2
FailedAfter 6 | aitest.newRig: t.Fatal(err) #2
FailedAfter 7 | aitest.newRig: t.Fatal(err) #2
FailedAfter 8 | aitest.newRig: t.Fatal(err) #2
FailedAfter 9 | aitest.newRig: t.Fatal(err) #2
FailedAfter 10 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
FailedAfter 11 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
FailedAfter 12 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
FailedAfter 13 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
FailedAfter 14 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
FailedAfter 15 | aitest.testFailedAfter: t.Fatalf("failed after = %v", err)
FailedAfter 16 | aitest.testFailedAfter: t.Fatalf("failed after = %v", err)
FailedAfter 17 | aitest.testFailedAfter: t.Fatalf("failed after = %v", err)
FailedAfter 18 | aitest.testFailedAfter: t.Fatalf("failed after = %v", err)
FailedAfter 19 | aitest.testFailedAfter: t.Fatalf("failed after = %v", err)
FailedAfter 20 | aitest.(*rig).state: t.Fatal(err)
FailedAfter 21 | aitest.testFailedAfter: t.Fatalf("decisions again = %v", err)
FailedAfter 22 | aitest.testFailedAfter: t.Fatalf("goes on = %+v, %v, runs %d", res2, err, r.runs.Load())
FailedAfter 23 | aitest.testFailedAfter: t.Fatalf("goes on = %+v, %v, runs %d", res2, err, r.runs.Load())
FailedAfter 24 | aitest.testFailedAfter: t.Fatalf("goes on = %+v, %v, runs %d", res2, err, r.runs.Load())
FailedAfter 25 | aitest.testFailedAfter: t.Fatalf("goes on = %+v, %v, runs %d", res2, err, r.runs.Load())
FailedAfter 26 | aitest.(*rig).state: t.Fatal(err)
Gate 1 | -
Gate 2 | aitest.newRig: t.Fatal(err) #2
Gate 3 | aitest.newRig: t.Fatal(err) #2
Gate 4 | aitest.newRig: t.Fatal(err) #2
Gate 5 | aitest.newRig: t.Fatal(err) #2
Gate 6 | aitest.newRig: t.Fatal(err) #2
Gate 7 | aitest.newRig: t.Fatal(err) #2
Gate 8 | aitest.newRig: t.Fatal(err) #2
Gate 9 | aitest.newRig: t.Fatal(err) #2
Gate 10 | aitest.testGate: t.Fatalf("not gated = %+v, %v", res, err)
LapsedFailed 1 | -
LapsedFailed 2 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 3 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 4 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 5 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 6 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 7 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 8 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 9 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 10 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LapsedFailed 11 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LapsedFailed 12 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LapsedFailed 13 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LapsedFailed 14 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LapsedFailed 15 | aitest.testLapsedFailed: t.Fatalf("ended calls = %v", err)
LapsedFailed 16 | aitest.testLapsedFailed: t.Fatalf("ended calls = %v", err)
LapsedFailed 17 | aitest.testLapsedFailed: t.Fatalf("ended calls = %v", err)
LapsedFailed 18 | aitest.testLapsedFailed: t.Fatalf("ended calls = %v", err)
LapsedFailed 19 | aitest.testLapsedFailed: t.Fatalf("ended calls = %v", err)
LapsedFailed 20 | aitest.testLapsedFailed: t.Fatalf("ended calls = %v", err)
LapsedFailed 21 | aitest.testLapsedFailed: t.Fatalf("ended calls = %v", err)
LapsedFailed 22 | aitest.testLapsedFailed: t.Fatalf("ended calls = %v", err)
LapsedFailed 23 | -
LapsedFailed 24 | -
LapsedFailed 25 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 26 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 27 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 28 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 29 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 30 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 31 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 32 | aitest.newRig: t.Fatal(err) #2
LapsedFailed 33 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LapsedFailed 34 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LapsedFailed 35 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LapsedFailed 36 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LapsedFailed 37 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LapsedFailed 38 | aitest.setBody: t.Fatal(err)
LapsedFailed 39 | aitest.testLapsedFailed: t.Fatalf("lapsed failed = %v", err)
LostSave 1 | -
LostSave 2 | aitest.newRig: t.Fatal(err) #2
LostSave 3 | aitest.newRig: t.Fatal(err) #2
LostSave 4 | aitest.newRig: t.Fatal(err) #2
LostSave 5 | aitest.newRig: t.Fatal(err) #2
LostSave 6 | aitest.newRig: t.Fatal(err) #2
LostSave 7 | aitest.newRig: t.Fatal(err) #2
LostSave 8 | aitest.newRig: t.Fatal(err) #2
LostSave 9 | aitest.newRig: t.Fatal(err) #2
LostSave 10 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LostSave 11 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LostSave 12 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LostSave 13 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LostSave 14 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
LostSave 15 | aitest.testLostSave: t.Fatalf("lost save = %v, state %s", err, r.state(t, res.Pause.ID))
LostSave 16 | aitest.testLostSave: t.Fatalf("lost save = %v, state %s", err, r.state(t, res.Pause.ID))
LostSave 17 | -
LostSave 18 | aitest.testLostSave: t.Fatalf("lost save = %v, state %s", err, r.state(t, res.Pause.ID))
LostSave 19 | -
LostSave 20 | aitest.(*rig).state: t.Fatal(err)
NotYours 1 | -
NotYours 2 | aitest.newRig: t.Fatal(err) #2
NotYours 3 | aitest.newRig: t.Fatal(err) #2
NotYours 4 | aitest.newRig: t.Fatal(err) #2
NotYours 5 | aitest.newRig: t.Fatal(err) #2
NotYours 6 | aitest.newRig: t.Fatal(err) #2
NotYours 7 | aitest.newRig: t.Fatal(err) #2
NotYours 8 | aitest.newRig: t.Fatal(err) #2
NotYours 9 | aitest.newRig: t.Fatal(err) #2
NotYours 10 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
NotYours 11 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
NotYours 12 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
NotYours 13 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
NotYours 14 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
NotYours 15 | aitest.testNotYours: t.Fatalf("agent %+v = %v", a, err)
NotYours 16 | aitest.testNotYours: t.Fatalf("agent %+v = %v", a, err)
NotYours 17 | aitest.testNotYours: t.Fatalf("unknown = %v", err)
NotYours 18 | aitest.testNotYours: t.Fatalf("lapsed = %v", err)
PauseAgain 1 | -
PauseAgain 2 | aitest.newRig: t.Fatal(err) #2
PauseAgain 3 | aitest.newRig: t.Fatal(err) #2
PauseAgain 4 | aitest.newRig: t.Fatal(err) #2
PauseAgain 5 | aitest.newRig: t.Fatal(err) #2
PauseAgain 6 | aitest.newRig: t.Fatal(err) #2
PauseAgain 7 | aitest.newRig: t.Fatal(err) #2
PauseAgain 8 | aitest.newRig: t.Fatal(err) #2
PauseAgain 9 | aitest.newRig: t.Fatal(err) #2
PauseAgain 10 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
PauseAgain 11 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
PauseAgain 12 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
PauseAgain 13 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
PauseAgain 14 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
PauseAgain 15 | aitest.testPauseAgain: t.Fatalf("again = %+v, %v", res2, err)
PauseAgain 16 | aitest.testPauseAgain: t.Fatalf("again = %+v, %v", res2, err)
PauseAgain 17 | aitest.testPauseAgain: t.Fatalf("again = %+v, %v", res2, err)
PauseAgain 18 | aitest.testPauseAgain: t.Fatalf("again = %+v, %v", res2, err)
PauseAgain 19 | aitest.testPauseAgain: t.Fatalf("again = %+v, %v", res2, err)
PauseAgain 20 | aitest.testPauseAgain: t.Fatalf("again = %+v, %v", res2, err)
PauseAgain 21 | aitest.testPauseAgain: t.Fatalf("again = %+v, %v", res2, err)
PauseAgain 22 | aitest.testPauseAgain: t.Fatalf("again = %+v, %v", res2, err)
PauseAgain 23 | aitest.testPauseAgain: t.Fatalf("again = %+v, %v", res2, err)
PauseAgain 24 | aitest.(*rig).state: t.Fatal(err)
PauseAgain 25 | aitest.(*rig).state: t.Fatal(err)
PauseResume 1 | -
PauseResume 2 | aitest.newRig: t.Fatal(err) #2
PauseResume 3 | aitest.newRig: t.Fatal(err) #2
PauseResume 4 | aitest.newRig: t.Fatal(err) #2
PauseResume 5 | aitest.newRig: t.Fatal(err) #2
PauseResume 6 | aitest.newRig: t.Fatal(err) #2
PauseResume 7 | aitest.newRig: t.Fatal(err) #2
PauseResume 8 | aitest.newRig: t.Fatal(err) #2
PauseResume 9 | aitest.newRig: t.Fatal(err) #2
PauseResume 10 | aitest.testPauseResume: t.Fatalf("paused = %+v, %v", res, err)
PauseResume 11 | aitest.testPauseResume: t.Fatalf("paused = %+v, %v", res, err)
PauseResume 12 | aitest.testPauseResume: t.Fatalf("paused = %+v, %v", res, err)
PauseResume 13 | aitest.testPauseResume: t.Fatalf("paused = %+v, %v", res, err)
PauseResume 14 | aitest.testPauseResume: t.Fatalf("paused = %+v, %v", res, err)
PauseResume 15 | aitest.testPauseResume: t.Fatalf("pause = %+v, %v", p, err)
PauseResume 16 | aitest.testPauseResume: t.Fatalf("resumed = %+v, %v", res2, err)
PauseResume 17 | aitest.testPauseResume: t.Fatalf("resumed = %+v, %v", res2, err)
PauseResume 18 | aitest.testPauseResume: t.Fatalf("resumed = %+v, %v", res2, err)
PauseResume 19 | aitest.testPauseResume: t.Fatalf("resumed = %+v, %v", res2, err)
PauseResume 20 | aitest.testPauseResume: t.Fatalf("resumed = %+v, %v", res2, err)
PauseResume 21 | aitest.testPauseResume: t.Fatalf("resumed finished = %+v", f)
PauseResume 22 | aitest.(*rig).state: t.Fatal(err)
PauseResume 23 | aitest.testPauseResume: t.Fatalf("second = %v", err)
Race 1 | -
Race 2 | aitest.newRig: t.Fatal(err) #2
Race 3 | aitest.newRig: t.Fatal(err) #2
Race 4 | aitest.newRig: t.Fatal(err) #2
Race 5 | aitest.newRig: t.Fatal(err) #2
Race 6 | aitest.newRig: t.Fatal(err) #2
Race 7 | aitest.newRig: t.Fatal(err) #2
Race 8 | aitest.newRig: t.Fatal(err) #2
Race 9 | aitest.newRig: t.Fatal(err) #2
Race 10 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Race 11 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Race 12 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Race 13 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Race 14 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Race * | aitest.testRace: t.Fatalf("runs %d, errs %v", r.runs.Load(), errs) || aitest.testRace: t.Fatalf("loser = %v", err) || -
StoreFails 1 | -
StoreFails 2 | aitest.newRig: t.Fatal(err) #2
StoreFails 3 | aitest.newRig: t.Fatal(err) #2
StoreFails 4 | aitest.newRig: t.Fatal(err) #2
StoreFails 5 | aitest.newRig: t.Fatal(err) #2
StoreFails 6 | aitest.newRig: t.Fatal(err) #2
StoreFails 7 | aitest.newRig: t.Fatal(err) #2
StoreFails 8 | aitest.newRig: t.Fatal(err) #2
StoreFails 9 | aitest.newRig: t.Fatal(err) #2
StoreFails 10 | aitest.refuse: t.Fatal(err) #4
StoreFails 11 | -
StoreFails 12 | -
StoreFails 13 | -
StoreFails 14 | -
StoreFails 15 | -
StoreFails 16 | -
StoreFails 17 | aitest.newRig: t.Fatal(err) #2
StoreFails 18 | aitest.newRig: t.Fatal(err) #2
StoreFails 19 | aitest.newRig: t.Fatal(err) #2
StoreFails 20 | aitest.newRig: t.Fatal(err) #2
StoreFails 21 | aitest.newRig: t.Fatal(err) #2
StoreFails 22 | aitest.newRig: t.Fatal(err) #2
StoreFails 23 | aitest.newRig: t.Fatal(err) #2
StoreFails 24 | aitest.newRig: t.Fatal(err) #2
StoreFails 25 | aitest.testStoreFails.func3: t.Fatal(err)
StoreFails 26 | aitest.refuse: t.Fatal(err) #4
StoreFails 27 | -
StoreFails 28 | -
StoreFails 29 | -
StoreFails 30 | -
StoreFails 31 | -
StoreFails 32 | aitest.newRig: t.Fatal(err) #2
StoreFails 33 | aitest.newRig: t.Fatal(err) #2
StoreFails 34 | aitest.newRig: t.Fatal(err) #2
StoreFails 35 | aitest.newRig: t.Fatal(err) #2
StoreFails 36 | aitest.newRig: t.Fatal(err) #2
StoreFails 37 | aitest.newRig: t.Fatal(err) #2
StoreFails 38 | aitest.newRig: t.Fatal(err) #2
StoreFails 39 | aitest.newRig: t.Fatal(err) #2
StoreFails 40 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 41 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 42 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 43 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 44 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 45 | aitest.refuse: t.Fatal(err) #4
StoreFails 46 | -
StoreFails 47 | -
StoreFails 48 | -
StoreFails 49 | aitest.newRig: t.Fatal(err) #2
StoreFails 50 | aitest.newRig: t.Fatal(err) #2
StoreFails 51 | aitest.newRig: t.Fatal(err) #2
StoreFails 52 | aitest.newRig: t.Fatal(err) #2
StoreFails 53 | aitest.newRig: t.Fatal(err) #2
StoreFails 54 | aitest.newRig: t.Fatal(err) #2
StoreFails 55 | aitest.newRig: t.Fatal(err) #2
StoreFails 56 | aitest.newRig: t.Fatal(err) #2
StoreFails 57 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 58 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 59 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 60 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 61 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 62 | aitest.refuse: t.Fatal(err) #4
StoreFails 63 | -
StoreFails 64 | -
StoreFails 65 | -
StoreFails 66 | -
StoreFails 67 | aitest.newRig: t.Fatal(err) #2
StoreFails 68 | aitest.newRig: t.Fatal(err) #2
StoreFails 69 | aitest.newRig: t.Fatal(err) #2
StoreFails 70 | aitest.newRig: t.Fatal(err) #2
StoreFails 71 | aitest.newRig: t.Fatal(err) #2
StoreFails 72 | aitest.newRig: t.Fatal(err) #2
StoreFails 73 | aitest.newRig: t.Fatal(err) #2
StoreFails 74 | aitest.newRig: t.Fatal(err) #2
StoreFails 75 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 76 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 77 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 78 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 79 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 80 | aitest.refuse: t.Fatal(err) #4
StoreFails 81 | aitest.testStoreFails.func6: t.Fatalf("lost claim = %v", err)
StoreFails 82 | aitest.testStoreFails.func6: t.Fatalf("lost claim = %v", err)
StoreFails 83 | aitest.testStoreFails.func6: t.Fatalf("unknown = %v", err)
StoreFails 84 | -
StoreFails 85 | aitest.newRig: t.Fatal(err) #2
StoreFails 86 | aitest.newRig: t.Fatal(err) #2
StoreFails 87 | aitest.newRig: t.Fatal(err) #2
StoreFails 88 | aitest.newRig: t.Fatal(err) #2
StoreFails 89 | aitest.newRig: t.Fatal(err) #2
StoreFails 90 | aitest.newRig: t.Fatal(err) #2
StoreFails 91 | aitest.newRig: t.Fatal(err) #2
StoreFails 92 | aitest.newRig: t.Fatal(err) #2
StoreFails 93 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 94 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 95 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 96 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 97 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 98 | aitest.setBody: t.Fatal(err)
StoreFails 99 | aitest.refuse: t.Fatal(err) #4
StoreFails 100 | aitest.testStoreFails.func7: t.Fatalf("lost settle = %v", err)
StoreFails 101 | aitest.testStoreFails.func7: t.Fatalf("lost settle = %v", err)
StoreFails 102 | -
StoreFails 103 | aitest.newRig: t.Fatal(err) #2
StoreFails 104 | aitest.newRig: t.Fatal(err) #2
StoreFails 105 | aitest.newRig: t.Fatal(err) #2
StoreFails 106 | aitest.newRig: t.Fatal(err) #2
StoreFails 107 | aitest.newRig: t.Fatal(err) #2
StoreFails 108 | aitest.newRig: t.Fatal(err) #2
StoreFails 109 | aitest.newRig: t.Fatal(err) #2
StoreFails 110 | aitest.newRig: t.Fatal(err) #2
StoreFails 111 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 112 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 113 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 114 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 115 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 116 | aitest.refuse: t.Fatal(err) #4
StoreFails 117 | aitest.testStoreFails.func8: t.Fatalf("save = %v", err)
StoreFails 118 | aitest.testStoreFails.func8: t.Fatalf("save = %v", err)
StoreFails 119 | -
StoreFails 120 | -
StoreFails 121 | aitest.(*rig).state: t.Fatal(err)
StoreFails 122 | -
StoreFails 123 | aitest.newRig: t.Fatal(err) #2
StoreFails 124 | aitest.newRig: t.Fatal(err) #2
StoreFails 125 | aitest.newRig: t.Fatal(err) #2
StoreFails 126 | aitest.newRig: t.Fatal(err) #2
StoreFails 127 | aitest.newRig: t.Fatal(err) #2
StoreFails 128 | aitest.newRig: t.Fatal(err) #2
StoreFails 129 | aitest.newRig: t.Fatal(err) #2
StoreFails 130 | aitest.newRig: t.Fatal(err) #2
StoreFails 131 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 132 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 133 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 134 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 135 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 136 | aitest.setBody: t.Fatal(err)
StoreFails 137 | aitest.refuse: t.Fatal(err) #4
StoreFails 138 | -
StoreFails 139 | -
StoreFails 140 | aitest.testStoreFails.func9: t.Fatalf("unknown = %v", err)
StoreFails 141 | -
StoreFails 142 | aitest.newRig: t.Fatal(err) #2
StoreFails 143 | aitest.newRig: t.Fatal(err) #2
StoreFails 144 | aitest.newRig: t.Fatal(err) #2
StoreFails 145 | aitest.newRig: t.Fatal(err) #2
StoreFails 146 | aitest.newRig: t.Fatal(err) #2
StoreFails 147 | aitest.newRig: t.Fatal(err) #2
StoreFails 148 | aitest.newRig: t.Fatal(err) #2
StoreFails 149 | aitest.newRig: t.Fatal(err) #2
StoreFails 150 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 151 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 152 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 153 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 154 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
StoreFails 155 | aitest.testStoreFails.func10: t.Fatal(err)
StoreFails 156 | -
StoreFails 157 | aitest.testStoreFails.func10: t.Fatal(err) #2
StoreFails 158 | -
StreamStopped 1 | -
StreamStopped 2 | aitest.newRig: t.Fatal(err) #2
StreamStopped 3 | aitest.newRig: t.Fatal(err) #2
StreamStopped 4 | aitest.newRig: t.Fatal(err) #2
StreamStopped 5 | aitest.newRig: t.Fatal(err) #2
StreamStopped 6 | aitest.newRig: t.Fatal(err) #2
StreamStopped 7 | aitest.newRig: t.Fatal(err) #2
StreamStopped 8 | aitest.newRig: t.Fatal(err) #2
StreamStopped 9 | aitest.newRig: t.Fatal(err) #2
StreamStopped 10 | aitest.testStreamStopped: t.Fatalf("pause = %+v, %v", p, err)
StreamStopped 11 | aitest.testStreamStopped: t.Fatalf("pause = %+v, %v", p, err)
StreamStopped 12 | aitest.testStreamStopped: t.Fatalf("pause = %+v, %v", p, err)
StreamStopped 13 | aitest.testStreamStopped: t.Fatalf("pause = %+v, %v", p, err)
StreamStopped 14 | aitest.testStreamStopped: t.Fatalf("pause = %+v, %v", p, err)
StreamStopped 15 | aitest.testStreamStopped: t.Fatalf("pause = %+v, %v", p, err)
StreamStopped 16 | aitest.testStreamStopped: t.Fatalf("resume = %+v, %v", rs, err)
StreamStopped 17 | aitest.testStreamStopped: t.Fatalf("resume = %+v, %v", rs, err)
StreamStopped 18 | aitest.testStreamStopped: t.Fatalf("resume = %+v, %v", rs, err)
StreamStopped 19 | aitest.testStreamStopped: t.Fatalf("resume = %+v, %v", rs, err)
StreamStopped 20 | -
Table 1 | -
Table 2 | aitest.newRig: t.Fatal(err) #2
Table 3 | aitest.newRig: t.Fatal(err) #2
Table 4 | aitest.newRig: t.Fatal(err) #2
Table 5 | aitest.newRig: t.Fatal(err) #2
Table 6 | aitest.newRig: t.Fatal(err) #2
Table 7 | aitest.newRig: t.Fatal(err) #2
Table 8 | aitest.newRig: t.Fatal(err) #2
Table 9 | aitest.newRig: t.Fatal(err) #2
Table 10 | -
Table 11 | aitest.testTable: t.Fatal(err)
Table 12 | -
Table 13 | aitest.testTable: t.Fatal(err) #2
Table 14 | aitest.testTable: t.Fatal(err) #3
Table 15 | aitest.testTable: t.Fatalf("clash = %v", err)
Table 16 | -
Trim 1 | -
Trim 2 | aitest.newRig: t.Fatal(err) #2
Trim 3 | aitest.newRig: t.Fatal(err) #2
Trim 4 | aitest.newRig: t.Fatal(err) #2
Trim 5 | aitest.newRig: t.Fatal(err) #2
Trim 6 | aitest.newRig: t.Fatal(err) #2
Trim 7 | aitest.newRig: t.Fatal(err) #2
Trim 8 | aitest.newRig: t.Fatal(err) #2
Trim 9 | aitest.newRig: t.Fatal(err) #2
Trim 10 | aitest.testTrim: t.Fatal(err)
Trim 11 | aitest.testTrim: t.Fatal(err)
Trim 12 | aitest.testTrim: t.Fatal(err)
Trim 13 | aitest.testTrim: t.Fatal(err)
Trim 14 | aitest.testTrim: t.Fatal(err) #2
Trim 15 | aitest.testTrim: t.Fatal(err) #2
Trim 16 | aitest.testTrim: t.Fatal(err) #2
Trim 17 | aitest.testTrim: t.Fatal(err) #2
Trim 18 | aitest.testTrim: t.Fatal(err) #2
Trim 19 | aitest.testTrim: t.Fatalf("left = %+v, %v", rows, err)
Trim 20 | aitest.testTrim: t.Fatalf("no owner = %v", err)
Unknown 1 | -
Unknown 2 | aitest.newRig: t.Fatal(err) #2
Unknown 3 | aitest.newRig: t.Fatal(err) #2
Unknown 4 | aitest.newRig: t.Fatal(err) #2
Unknown 5 | aitest.newRig: t.Fatal(err) #2
Unknown 6 | aitest.newRig: t.Fatal(err) #2
Unknown 7 | aitest.newRig: t.Fatal(err) #2
Unknown 8 | aitest.newRig: t.Fatal(err) #2
Unknown 9 | aitest.newRig: t.Fatal(err) #2
Unknown 10 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Unknown 11 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Unknown 12 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Unknown 13 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Unknown 14 | aitest.(*rig).pause: t.Fatalf("run = %+v, %v; want a pause", res, err)
Unknown 15 | aitest.testUnknown: t.Fatalf("unknown = %+v, %v", res2, err)
Unknown 16 | aitest.testUnknown: t.Fatalf("unknown = %+v, %v", res2, err)
Unknown 17 | aitest.testUnknown: t.Fatalf("unknown = %+v, %v", res2, err)
Unknown 18 | aitest.testUnknown: t.Fatalf("unknown = %+v, %v", res2, err)
Unknown 19 | -
Unknown 20 | aitest.testUnknown: t.Fatalf("outcomes = %v", p.Outcomes)
`
