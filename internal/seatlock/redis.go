package seatlock

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

const queueIndex = "seatlock:go:queue:events"
const admitBatch = 50
const activeCapacity = 100
const admissionTTL = 10 * time.Minute

func queueKeys(id int64) (wait, active, tokenPrefix string) {
	base := fmt.Sprintf("seatlock:go:queue:%d:", id)
	return base + "wait", base + "active", base + "token:"
}

var enqueueScript = redis.NewScript(`
	if redis.call('EXISTS',KEYS[3])==0 then
	  redis.call('ZADD',KEYS[1],'NX',ARGV[1],ARGV[2])
	  redis.call('SADD',KEYS[2],ARGV[3])
	end
	return 1
`)

var admitScript = redis.NewScript(`
	redis.call('ZREMRANGEBYSCORE',KEYS[2],'-inf',ARGV[1])
	local limit=math.min(tonumber(ARGV[3]),tonumber(ARGV[2])-redis.call('ZCARD',KEYS[2]))
	if limit>0 then
	  local users=redis.call('ZRANGE',KEYS[1],0,limit-1)
	  for i,user in ipairs(users) do
	    redis.call('ZREM',KEYS[1],user)
	    redis.call('ZADD',KEYS[2],tonumber(ARGV[1])+tonumber(ARGV[4]),user)
	    redis.call('PSETEX',KEYS[3]..user,ARGV[4],ARGV[5+i])
	  end
	end
	if redis.call('ZCARD',KEYS[1])==0 then redis.call('SREM',KEYS[4],ARGV[5]) end
	return 1
`)

func (a *App) joinQueue(c *gin.Context) {
	id, ok := positiveID(c, "eventId")
	if !ok {
		return
	}
	ctx := c.Request.Context()
	event, err := a.findEvent(ctx, id)
	if err != nil {
		respondError(c, err)
		return
	}
	if !event.QueueEnabled {
		problem(c, 400, "This event has no waiting room; book directly")
		return
	}
	wait, _, prefix := queueKeys(id)
	user := caller(c).ID
	if err := enqueueScript.Run(ctx, a.redis, []string{wait, queueIndex, prefix + user}, time.Now().UnixMilli(), user, id).Err(); err != nil {
		respondError(c, err)
		return
	}
	a.writeQueueStatus(c, id, user)
}

func (a *App) queueStatus(c *gin.Context) {
	id, ok := positiveID(c, "eventId")
	if !ok {
		return
	}
	a.writeQueueStatus(c, id, caller(c).ID)
}

func (a *App) writeQueueStatus(c *gin.Context, id int64, user string) {
	ctx := c.Request.Context()
	wait, _, prefix := queueKeys(id)
	status := gin.H{"state": "NOT_IN_QUEUE", "position": nil, "estimatedWaitSeconds": nil, "admissionToken": nil, "admissionExpiresAt": nil}
	token, err := a.redis.Get(ctx, prefix+user).Result()
	if err == nil {
		ttl, err := a.redis.PTTL(ctx, prefix+user).Result()
		if err != nil {
			respondError(c, err)
			return
		}
		if ttl > 0 {
			status["state"], status["admissionToken"], status["admissionExpiresAt"] = "ADMITTED", token, time.Now().UTC().Add(ttl)
			c.JSON(200, status)
			return
		}
	} else if !errors.Is(err, redis.Nil) {
		respondError(c, err)
		return
	}
	rank, err := a.redis.ZRank(ctx, wait, user).Result()
	if err == nil {
		status["state"], status["position"], status["estimatedWaitSeconds"] = "WAITING", rank+1, (rank+admitBatch)/admitBatch
	} else if !errors.Is(err, redis.Nil) {
		respondError(c, err)
		return
	}
	c.JSON(200, status)
}

func (a *App) requireAdmission(ctx context.Context, id int64, user, provided string) error {
	_, _, prefix := queueKeys(id)
	token, err := a.redis.Get(ctx, prefix+user).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return err
	}
	if token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(provided)) != 1 {
		return failure{403, fmt.Sprintf("This event uses a waiting room: join via POST /api/events/%d/queue and send X-Queue-Token", id)}
	}
	return nil
}

func (a *App) admitWaiting(ctx context.Context) error {
	events, err := a.redis.SMembers(ctx, queueIndex).Result()
	if err != nil {
		return err
	}
	for _, value := range events {
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return err
		}
		wait, active, prefix := queueKeys(id)
		args := []any{time.Now().UnixMilli(), activeCapacity, admitBatch, admissionTTL.Milliseconds(), id}
		for i := 0; i < admitBatch; i++ {
			token, err := randomString(16)
			if err != nil {
				return err
			}
			args = append(args, token)
		}
		if err := admitScript.Run(ctx, a.redis, []string{wait, active, prefix, queueIndex}, args...).Err(); err != nil {
			return err
		}
	}
	return nil
}

var rateScript = redis.NewScript(`
	local now=tonumber(ARGV[1])
	local capacity=tonumber(ARGV[2])
	local refill=tonumber(ARGV[3])
	local values=redis.call('HMGET',KEYS[1],'tokens','updated')
	local tokens=tonumber(values[1]) or capacity
	local updated=tonumber(values[2]) or now
	tokens=math.min(capacity,tokens+math.max(0,now-updated)*refill/1000)
	local allowed=0
	if tokens>=1 then tokens=tokens-1 allowed=1 end
	redis.call('HSET',KEYS[1],'tokens',tokens,'updated',now)
	redis.call('PEXPIRE',KEYS[1],math.ceil(capacity/refill*1000))
	return allowed
`)

func (a *App) allow(c *gin.Context, key string, capacity int, refill float64) bool {
	if !a.config.RateLimit {
		return true
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 500*time.Millisecond)
	defer cancel()
	ok, err := rateScript.Run(ctx, a.redis, []string{"seatlock:go:rate:" + key}, time.Now().UnixMilli(), capacity, refill).Int()
	if err != nil {
		return true
	}
	if ok == 1 {
		return true
	}
	c.Header("Retry-After", strconv.Itoa(int(1/refill)+1))
	problem(c, 429, "Too many requests. Please try again shortly.")
	return false
}

func (a *App) authLimit(c *gin.Context) {
	if a.allow(c, "login:"+c.ClientIP(), 10, 0.1) {
		c.Next()
	}
}

func (a *App) bookingLimit(c *gin.Context) {
	if a.allow(c, "ip:"+c.ClientIP(), 200, 50) && a.allow(c, "user:"+caller(c).ID, 20, 5) {
		c.Next()
	}
}
