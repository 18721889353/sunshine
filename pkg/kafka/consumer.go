package kafka

import (
	"context"
	"fmt"
	"time"

	"github.com/IBM/sarama"

	"github.com/18721889353/sunshine/pkg/logger"
)

// ---------------------------------- consume group---------------------------------------

// ConsumerGroup consume group
type ConsumerGroup struct {
	Group            sarama.ConsumerGroup
	groupID          string
	autoCommitEnable bool
}

// InitConsumerGroup init consumer group
func InitConsumerGroup(addrs []string, groupID string, opts ...ConsumerOption) (*ConsumerGroup, error) {
	o := defaultConsumerOptions()
	o.apply(opts...)

	var config *sarama.Config
	if o.config != nil {
		config = o.config
	} else {
		config = sarama.NewConfig()
		config.Version = o.version
		config.Consumer.Group.Rebalance.GroupStrategies = o.groupStrategies
		config.Consumer.Offsets.Initial = o.offsetsInitial
		config.Consumer.Offsets.AutoCommit.Enable = o.offsetsAutoCommitEnable
		config.Consumer.Offsets.AutoCommit.Interval = o.offsetsAutoCommitInterval
		config.ClientID = o.clientID
		if o.tlsConfig != nil {
			config.Net.TLS.Config = o.tlsConfig
			config.Net.TLS.Enable = true
		}
	}

	consumer, err := sarama.NewConsumerGroup(addrs, groupID, config)
	if err != nil {
		return nil, err
	}
	return &ConsumerGroup{
		Group:            consumer,
		groupID:          groupID,
		autoCommitEnable: config.Consumer.Offsets.AutoCommit.Enable,
	}, nil
}

// Consume consume messages
func (c *ConsumerGroup) Consume(ctx context.Context, topics []string, handleMessageFn HandleMessageFn) error {
	handler := &defaultConsumerHandler{
		ctx:              ctx,
		handleMessageFn:  handleMessageFn,
		autoCommitEnable: c.autoCommitEnable,
	}

	err := c.Group.Consume(ctx, topics, handler)
	if err != nil {
		logger.ErrorWithCtx(ctx, "failed to consume messages",
			logger.String("group_id", c.groupID),
			logger.Any("topics", topics),
			logger.Err(err))
		return err
	}
	return nil
}

// ConsumeCustom consume messages for custom handler, you need to implement the sarama.ConsumerGroupHandler interface
func (c *ConsumerGroup) ConsumeCustom(ctx context.Context, topics []string, handler sarama.ConsumerGroupHandler) error {
	err := c.Group.Consume(ctx, topics, handler)
	if err != nil {
		logger.ErrorWithCtx(ctx, "failed to consume messages",
			logger.String("group_id", c.groupID),
			logger.Any("topics", topics),
			logger.Err(err))
		return err
	}
	return nil
}

// Close 关闭消费者组
// 守卫方向必须是"非空才关"：写成 if c == nil || c.Group == nil { return c.Group.Close() } 会同时踩中两个坑——
// 正常路径直接 return nil 什么也没关（broker 连接与心跳/重平衡协程永久残留），
// 而空路径去解引用 nil 接口必 panic。
func (c *ConsumerGroup) Close() error {
	if c == nil || c.Group == nil {
		return nil
	}
	return c.Group.Close()
}

type defaultConsumerHandler struct {
	ctx              context.Context
	handleMessageFn  HandleMessageFn
	autoCommitEnable bool
}

// Setup is run at the beginning of a new session, before ConsumeClaim
func (h *defaultConsumerHandler) Setup(sess sarama.ConsumerGroupSession) error {
	logger.InfoWithCtx(h.ctx, "consumer group session [setup]", logger.Any("claims", sess.Claims()))
	return nil
}

// Cleanup is run at the end of a session, once all ConsumeClaim goroutines have exited
func (h *defaultConsumerHandler) Cleanup(sess sarama.ConsumerGroupSession) error {
	logger.InfoWithCtx(h.ctx, "consumer group session [cleanup]", logger.Any("claims", sess.Claims()))
	return nil
}

// ConsumeClaim consumes messages
func (h *defaultConsumerHandler) ConsumeClaim(sess sarama.ConsumerGroupSession, claim sarama.ConsumerGroupClaim) (err error) {
	// panic 恢复：不递归调用自身（原实现递归，若 panic 来自业务 handler 会
	// 再次 panic → 无限递归栈溢出）。改为记指标 + 日志后直接返回，
	// 由 sarama 的消费组会话机制决定是否重建会话重试。
	// panic 后必须返回 error：sarama 对 ConsumeClaim 返回 nil 视为 claim
	// 正常结束，不会重建会话——该分区将静默停止消费，直到下次 rebalance
	// （无成员变化则永不发生）。返回 error 才会记入 session error 触发重平衡。
	// 必须用单个 defer：recover 后直接赋给命名返回值 err。
	// 若拆成"recover 设 panicErr" + "另一 defer 赋 err"，LIFO 会让赋值 defer 先跑
	// （panicErr 还是 nil）→ err 保持 nil → sarama 视为正常结束 → 分区静默停止。
	defer func() {
		if e := recover(); e != nil {
			observeKafkaPanic("kafka-consume")
			logger.ErrorWithCtx(h.ctx, "panic occurred while consuming messages, claim aborted", logger.Any("error", e))
			err = fmt.Errorf("kafka consume claim panic: %v", e)
		}
	}()

	for {
		select {
		case <-h.ctx.Done():
			return nil
		case msg, ok := <-claim.Messages():
			if !ok {
				return nil
			}
			if err := h.handleOne(sess, msg); err != nil {
				// handleOne 内部已记录日志 + 指标；此处不再处理（保证 errcheck 合规）。
				// 注意：失败消息必须已 MarkMessage（见 handleOne），
				// 否则后续成功消息 Commit 会跨过本条导致丢消息。
				continue
			}
		}
	}
}

// handleOne 处理单条消息：从消息头恢复上游链路起消费 span，按 handler 结果统一收尾状态。
// 说明：HandleMessageFn 签名不接收 context（既有 API，不改动），故消费 span 只能覆盖
// “调用 handler”这一层并在消息维度串联生产-消费链路，无法把 span 注入 handler 内部子调用。
func (h *defaultConsumerHandler) handleOne(sess sarama.ConsumerGroupSession, msg *sarama.ConsumerMessage) (err error) {
	_, span := startConsumerSpan(h.ctx, msg)
	start := time.Now()
	defer func() { observeKafkaConsume(msg.Topic, err, time.Since(start)) }()
	defer span.End()

	err = h.handleMessageFn(msg)
	markConsumeResult(span, err)
	// 无论成功失败都 MarkMessage：若失败不标记，后续成功消息 Commit 会
	// 跨过本条（offset 连续推进）导致本条永久丢失、重启不重投。
	// 框架不阻塞消费——失败语义（重试/死信/告警）由 handler 自行决定。
	sess.MarkMessage(msg, "")
	if err != nil {
		logger.ErrorWithCtx(h.ctx, "failed to handle message", logger.Err(err))
		return err
	}
	if !h.autoCommitEnable {
		sess.Commit()
	}
	return err
}

// ---------------------------------- consume partition------------------------------------

// Consumer consume partition
type Consumer struct {
	C sarama.Consumer
}

// InitConsumer init consumer
func InitConsumer(addrs []string, opts ...ConsumerOption) (*Consumer, error) {
	o := defaultConsumerOptions()
	o.apply(opts...)

	var config *sarama.Config
	if o.config != nil {
		config = o.config
	} else {
		config = sarama.NewConfig()
		config.Version = o.version
		config.Consumer.Return.Errors = true
		config.ClientID = o.clientID
		if o.tlsConfig != nil {
			config.Net.TLS.Config = o.tlsConfig
			config.Net.TLS.Enable = true
		}
	}

	consumer, err := sarama.NewConsumer(addrs, config)
	if err != nil {
		return nil, err
	}

	return &Consumer{
		C: consumer,
	}, nil
}

// ConsumePartition consumer one partition, blocking
func (c *Consumer) ConsumePartition(ctx context.Context, topic string, partition int32, offset int64, handleFn HandleMessageFn) {
	defer func() {
		if e := recover(); e != nil {
			logger.ErrorWithCtx(ctx, "panic occurred while consuming messages", logger.Any("error", e))
			c.ConsumePartition(ctx, topic, partition, offset, handleFn)
		}
	}()

	pc, err := c.C.ConsumePartition(topic, partition, offset)
	if err != nil {
		logger.ErrorWithCtx(ctx, "failed to create partition consumer",
			logger.Err(err),
			logger.String("topic", topic),
			logger.Int32("partition", partition))
		return
	}
	// 分区消费者自带后台拉取协程，必须由调用方关闭：本函数无论正常退出(ctx 取消)、
	// 还是 panic 后重试，都要先把 pc 关掉，否则每个分区每轮重试都会多漏一个
	defer func() {
		if cerr := pc.Close(); cerr != nil {
			logger.WarnWithCtx(ctx, "failed to close partition consumer",
				logger.Err(cerr),
				logger.String("topic", topic),
				logger.Int32("partition", partition))
		}
	}()

	logger.InfoWithCtx(ctx, "start consuming partition",
		logger.String("topic", topic),
		logger.Int32("partition", partition),
		logger.Int64("offset", offset))

	for {
		select {
		case msg := <-pc.Messages():
			_, span := startConsumerSpan(ctx, msg)
			err = handleFn(msg)
			markConsumeResult(span, err)
			span.End()
			if err != nil {
				logger.WarnWithCtx(ctx, "failed to handle message",
					logger.Err(err),
					logger.String("topic", topic),
					logger.Int32("partition", partition),
					logger.Int64("offset", msg.Offset))
			}
		case err := <-pc.Errors():
			logger.ErrorWithCtx(ctx, "partition consumer error", logger.Any("err", err))
		case <-ctx.Done():
			return
		}
	}
}

// ConsumeAllPartition consumer all partitions, no blocking
func (c *Consumer) ConsumeAllPartition(ctx context.Context, topic string, offset int64, handleFn HandleMessageFn) {
	partitionList, err := c.C.Partitions(topic)
	if err != nil {
		logger.ErrorWithCtx(ctx, "failed to get partition", logger.Err(err))
		return
	}

	for _, partition := range partitionList {
		go func(partition int32, offset int64) {
			c.ConsumePartition(ctx, topic, partition, offset, handleFn)
		}(partition, offset)
	}
}

// Close the consumer
// 与 ConsumerGroup.Close 同一处守卫修正：非空时才真正关闭，空实例返回 nil 而非解引用。
func (c *Consumer) Close() error {
	if c == nil || c.C == nil {
		return nil
	}
	return c.C.Close()
}
