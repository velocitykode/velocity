package redis

// The keys, each under the prefix p:
//
//	p:seq               the last job id given
//	p:job:<id>          a job: q, name, payload, attempts, tp, ts and err
//	p:due:<q>:<name>    the ready jobs of a name on queue q, scored by when
//	                    each is due
//	p:run:<q>:<name>    their running jobs, scored by when each lease ends
//	p:failed:<q>:<name> their failed jobs
//	p:failed            every failed job, scored in the order they failed
//	p:fseq              the count of failures, for that order
//	p:names             each <q>:<name> pushed
//
// Queue and job names never hold a colon, so <q>:<name> splits one way.
// Times are milliseconds on the server's clock, from TIME. Each script
// takes the prefix as ARGV[1].

// head starts each script: the prefix and the server's time.
const head = `
local p = ARGV[1]
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
`

// fence follows head in the scripts that end a claim: ARGV[2] is the
// job's id, ARGV[3] its attempts and ARGV[4] its <q>:<name>. They return 0
// when the job was claimed again since.
const fence = `
local id, name = ARGV[2], ARGV[4]
local jk = p .. ':job:' .. id
local run = p .. ':run:' .. name
if redis.call('HGET', jk, 'attempts') ~= ARGV[3] or not redis.call('ZSCORE', run, id) then
	return 0
end
redis.call('ZREM', run, id)
`

// pushScript adds jobs: from ARGV[2], six values each, queue, name,
// payload, delay in ms, traceparent and tracestate.
const pushScript = head + `
for i = 2, #ARGV, 6 do
	local id = redis.call('INCR', p .. ':seq')
	local slot = ARGV[i] .. ':' .. ARGV[i + 1]
	redis.call('HSET', p .. ':job:' .. id, 'q', ARGV[i], 'name', ARGV[i + 1], 'payload', ARGV[i + 2], 'attempts', 0, 'tp', ARGV[i + 4], 'ts', ARGV[i + 5], 'err', '')
	redis.call('ZADD', p .. ':due:' .. slot, now + tonumber(ARGV[i + 3]), id)
	redis.call('SADD', p .. ':names', slot)
end
return 0
`

// clipLen is queue.MaxPayload+1: a claim gives at most that many bytes of
// a job's payload and trace headers, so a job a write to the server left
// far over MaxPayload keeps the reply under maxBulk, and the workers fail it
// alone.
const clipLen = "65537"

// claimScript leases up to ARGV[2] due jobs, oldest first, from ARGV[3]
// on in threes: a queue, a name and its lease in ms. A running job whose
// lease ended is due. It returns seven values per job: id, queue, name,
// payload, attempts, traceparent and tracestate, the last three cut to
// clipLen bytes.
const claimScript = head + `
local n = tonumber(ARGV[2])
local cand = {}
for i = 3, #ARGV, 3 do
	local slot, lease = ARGV[i] .. ':' .. ARGV[i + 1], tonumber(ARGV[i + 2])
	for _, key in ipairs({p .. ':run:' .. slot, p .. ':due:' .. slot}) do
		local r = redis.call('ZRANGEBYSCORE', key, '-inf', now, 'WITHSCORES', 'LIMIT', 0, n)
		for k = 1, #r, 2 do
			table.insert(cand, {tonumber(r[k + 1]), tonumber(r[k]), key, slot, lease, ARGV[i], ARGV[i + 1]})
		end
	end
end
table.sort(cand, function(a, b)
	if a[1] ~= b[1] then
		return a[1] < b[1]
	end
	return a[2] < b[2]
end)
local out = {}
for k = 1, math.min(n, #cand) do
	local c = cand[k]
	local jk = p .. ':job:' .. c[2]
	redis.call('ZREM', c[3], c[2])
	redis.call('ZADD', p .. ':run:' .. c[4], now + c[5], c[2])
	local a = redis.call('HINCRBY', jk, 'attempts', 1)
	local h = redis.call('HMGET', jk, 'payload', 'tp', 'ts')
	for x = 1, 3 do
		if h[x] then
			h[x] = string.sub(h[x], 1, ` + clipLen + `)
		end
	end
	for _, v in ipairs({c[2], c[6], c[7], h[1], a, h[2], h[3]}) do
		table.insert(out, v)
	end
end
return out
`

// doneScript deletes a job that succeeded.
const doneScript = head + fence + `
redis.call('DEL', jk)
return 1
`

// retryScript sets a job due after ARGV[5] ms, keeping ARGV[6] as its
// last error.
const retryScript = head + fence + `
redis.call('ZADD', p .. ':due:' .. name, now + tonumber(ARGV[5]), id)
redis.call('HSET', jk, 'err', ARGV[6])
return 1
`

// failScript keeps a job as failed, with ARGV[5] as its last error.
const failScript = head + fence + `
local f = redis.call('INCR', p .. ':fseq')
redis.call('ZADD', p .. ':failed', f, id)
redis.call('ZADD', p .. ':failed:' .. name, f, id)
redis.call('HSET', jk, 'err', ARGV[5])
return 1
`

// putBackScript sets a job due now, its claim not counted.
const putBackScript = head + fence + `
redis.call('HINCRBY', jk, 'attempts', -1)
redis.call('ZADD', p .. ':due:' .. name, now, id)
return 1
`

// countsScript returns four values per <q>:<name> with jobs: it, ready,
// running and failed.
const countsScript = head + `
local out = {}
for _, name in ipairs(redis.call('SMEMBERS', p .. ':names')) do
	local r = redis.call('ZCARD', p .. ':due:' .. name)
	local u = redis.call('ZCARD', p .. ':run:' .. name)
	local f = redis.call('ZCARD', p .. ':failed:' .. name)
	if r + u + f > 0 then
		for _, v in ipairs({name, r, u, f}) do
			table.insert(out, v)
		end
	end
end
return out
`

// failedScript returns the ARGV[2] jobs that failed last, newest first,
// five values each: id, queue, name, attempts and last error.
const failedScript = head + `
local out = {}
for _, id in ipairs(redis.call('ZREVRANGE', p .. ':failed', 0, tonumber(ARGV[2]) - 1)) do
	local h = redis.call('HMGET', p .. ':job:' .. id, 'q', 'name', 'attempts', 'err')
	for _, v in ipairs({tonumber(id), h[1], h[2], tonumber(h[3]), h[4]}) do
		table.insert(out, v)
	end
end
return out
`

// reviveScript sets failed jobs due now, their attempts reset: the one
// with id ARGV[2], or with 0 every one, of name ARGV[3] unless it is "".
// It returns how many it set.
const reviveScript = head + `
local id, name = ARGV[2], ARGV[3]
local ids = {id}
if id == '0' and name ~= '' then
	ids = {}
	for _, slot in ipairs(redis.call('SMEMBERS', p .. ':names')) do
		if string.sub(slot, -#name - 1) == ':' .. name then
			for _, j in ipairs(redis.call('ZRANGE', p .. ':failed:' .. slot, 0, -1)) do
				table.insert(ids, j)
			end
		end
	end
elseif id == '0' then
	ids = redis.call('ZRANGE', p .. ':failed', 0, -1)
end
local n = 0
for _, j in ipairs(ids) do
	local jk = p .. ':job:' .. j
	local h = redis.call('HMGET', jk, 'q', 'name')
	if h[2] and redis.call('ZSCORE', p .. ':failed', j) and (name == '' or h[2] == name) then
		local slot = h[1] .. ':' .. h[2]
		redis.call('ZREM', p .. ':failed', j)
		redis.call('ZREM', p .. ':failed:' .. slot, j)
		redis.call('HSET', jk, 'attempts', 0, 'err', '')
		redis.call('ZADD', p .. ':due:' .. slot, now, j)
		n = n + 1
	end
end
return n
`

// dropScript deletes the failed job with id ARGV[2], and returns 1 when
// there was one.
const dropScript = head + `
local id = ARGV[2]
if not redis.call('ZSCORE', p .. ':failed', id) then
	return 0
end
local jk = p .. ':job:' .. id
local h = redis.call('HMGET', jk, 'q', 'name')
redis.call('ZREM', p .. ':failed', id)
redis.call('ZREM', p .. ':failed:' .. h[1] .. ':' .. h[2], id)
redis.call('DEL', jk)
return 1
`
