require "json"
require "securerandom"
require "websocket/driver"

class RemoteAgentWebsocket
  PATH = "/api/remote-agent/stream"
  POLL_INTERVAL = 0.5
  HEARTBEAT_INTERVAL = 10
  HEARTBEAT_DEADLINE = 5
  SLOW_MILLISECONDS = 250
  RESULT_STATUSES = %w[running exited timed_out cancelled failed lost prepared destroyed succeeded].freeze

  def self.middleware(app)
    new(app)
  end

  def initialize(app)
    @app = app
  end

  def call(env)
    return @app.call(env) unless env["PATH_INFO"] == PATH && WebSocket::Driver.websocket?(env)
    token = env["HTTP_AUTHORIZATION"].to_s.delete_prefix("Bearer ")
    session = RemoteAgentSession.authenticate(token)
    return [ 401, { "content-type" => "application/json", "content-length" => "0" }, [] ] unless session && !session.remote_agent.execution_reporting_v2?

    RemoteAgentWebsocket::Connection.new(env, session).run
    [ -1, {}, [] ]
  rescue StandardError => e
    Rails.logger.warn("remote_agent_wss event=upgrade_failed error_class=#{e.class}")
    [ 401, { "content-type" => "application/json", "content-length" => "0" }, [] ]
  end

  class Connection
    attr_reader :env, :url

    def initialize(env, session)
      @env = env
      @session = session
      scheme = env["HTTPS"] == "on" || env["HTTP_X_FORWARDED_PROTO"] == "https" ? "wss" : "ws"
      @url = "#{scheme}://#{env['HTTP_HOST']}#{env['REQUEST_URI']}"
      @write_mutex = Mutex.new
      @driver_mutex = Mutex.new
      @close_mutex = Mutex.new
      @connection_id = SecureRandom.hex(16)
      @agent_ref = session.remote_agent.ref
      @generation = session.generation
      @trace = ENV["REMOTE_AGENT_WSS_TRACE"] == "1"
      @closed = false
      @last_pong = @opened_at = monotonic_time
      @driver = WebSocket::Driver.rack(self, protocols: [ "later-bender-agent-v1" ])
      @driver.set_header("X-Remote-Agent-Connection-Id", @connection_id)
      @driver.set_header("X-Remote-Agent-Generation", @generation.to_s)
      @driver.on(:open) do
        log_event("connection_opened")
        send_json({ "type" => "ready", "heartbeat_interval_seconds" => HEARTBEAT_INTERVAL })
      end
      @driver.on(:message) { |event| receive(event.data) }
      @driver.on(:close) { |event| close!("websocket_close", close_code: event.code) }
      @driver.on(:error) { log_event("protocol_error", level: :warn) }
    end

    def run
      @env["rack.hijack"].call
      @io = @env["rack.hijack_io"]
      @driver.start
      @reader = Thread.new do
        loop do
          bytes = @io.readpartial(16 * 1024)
          @driver.parse(bytes)
        end
      rescue EOFError
        close!("read_eof")
      rescue IOError, SystemCallError => e
        close!("read_error", error_class: e.class.name)
      rescue StandardError => e
        close!("reader_failed", error_class: e.class.name)
      end
      @writer = Thread.new { write_loop }
      @reader.join
      close!("reader_stopped")
      @writer.join
    end

    def write(value)
      started = nil
      @write_mutex.synchronize do
        unless @closed
          started = monotonic_time
          @io.write(value)
        end
      end
    rescue IOError, SystemCallError => e
      close!("write_error", error_class: e.class.name)
    ensure
      duration_ms = elapsed_ms(started)
      if duration_ms && duration_ms >= SLOW_MILLISECONDS
        log_event("slow_socket_write", level: :warn, duration_ms:, byte_size: value.bytesize)
      end
    end

    private

    def write_loop
      last_heartbeat = monotonic_time
      loop do
        break if @closed
        now = monotonic_time
        if now - @last_pong > HEARTBEAT_INTERVAL + HEARTBEAT_DEADLINE
          close!("heartbeat_deadline")
          break
        end
        if now - last_heartbeat >= HEARTBEAT_INTERVAL
          @pending_ping = [ SecureRandom.hex(8), now ]
          send_json({ "type" => "ping", "id" => @pending_ping.first }, event: "ping_sent", trace: true)
          last_heartbeat = now
        end
        begin
          dispatch_operations
        rescue ActiveRecord::RecordNotFound, SecurityError
          close!("dispatch_session_invalid")
          break
        rescue StandardError => e
          log_event("dispatch_failed", level: :warn, error_class: e.class.name)
        end
        sleep POLL_INTERVAL
      end
    end

    def receive(raw)
      message = JSON.parse(raw)
      case message.fetch("type")
      when "pong"
        @last_pong = monotonic_time
        ping_id, ping_sent_at = @pending_ping
        if ping_id && ping_id == message["id"] && ping_id != @matched_ping_id
          @matched_ping_id = ping_id
          @last_matched_pong = @last_pong
          @last_rtt_ms = elapsed_ms(ping_sent_at, @last_pong)
          log_event("pong_matched", trace: true, rtt_ms: @last_rtt_ms)
        else
          log_event("pong_unmatched", trace: true)
        end
      when "ping"
        send_json({ "type" => "pong", "id" => message.fetch("id") }, event: "pong_sent", trace: true)
      when "heartbeat"
        started = monotonic_time
        advertisement = Api::RemoteAgentProtocolController.new.send(:normalized_advertisement, message)
        database { RemoteAgentTransport.heartbeat(@session, advertisement) }
        @last_heartbeat = @last_pong = monotonic_time
        duration_ms = elapsed_ms(started, @last_heartbeat)
        log_event("heartbeat_committed", trace: duration_ms < SLOW_MILLISECONDS, duration_ms:)
      when "result"
        ingest_result(message, raw.bytesize)
      when "update_status"
        database { RemoteAgentTransport.record_update_status!(@session, message) }
      else
        raise ArgumentError, "unknown WSS message type"
      end
    rescue JSON::ParserError, KeyError, ArgumentError, ActiveRecord::RecordInvalid
      log_event("message_rejected", level: :warn)
      send_json({ "type" => "error", "code" => "validation_failed" })
    rescue ActiveRecord::RecordNotFound, SecurityError
      close!("message_session_or_resource_invalid")
    end

    def dispatch_operations
      started = monotonic_time
      if env["HTTP_X_REMOTE_AGENT_UPDATE_VERSION"] && (!@next_update || started >= @next_update)
        @next_update = started + 2
        target = database { RemoteAgentTransport.update_target(@session, env["HTTP_X_REMOTE_AGENT_UPDATE_VERSION"]) }
        send_json(target) if target
      end
      operations = database { RemoteAgentTransport.operations(@session) }.fetch("operations")
      duration_ms = elapsed_ms(started)
      if duration_ms >= SLOW_MILLISECONDS
        log_event("slow_dispatch_query", level: :warn, duration_ms:, operation_count: operations.size)
      end
      operations.each do |operation|
        fields = operation_log_fields(operation)
        kind = operation["type"]
        send_json({ "type" => "operation", "operation" => operation }, event: "operation_offered",
          trace: !fields[:execution] || kind == "poll_execution", **fields, kind:, batch_size: operations.size)
      end
    end

    def ingest_result(message, byte_size)
      operation_id = message.fetch("operation_id")
      fields = operation_log_fields(message)
      status = message["status"]
      fields[:status] = status if RESULT_STATUSES.include?(status)
      trace = !fields[:execution] || status == "running"
      started = monotonic_time
      log_event("result_received", trace:, **fields, byte_size:)
      payload = message.except("type")
      result = database { RemoteAgentTransport.result(@session, operation_id, payload) }
      duration_ms = elapsed_ms(started)
      log_event("result_ingested", trace: trace && duration_ms < SLOW_MILLISECONDS, **fields, duration_ms:)
      send_json(result.merge("type" => "ack"), event: "ack_sent", trace:, **fields)
    end

    def operation_log_fields(payload)
      {
        operation_id: payload["operation_id"].to_s[/\AWSOP-[0-9a-f]{32}\z/],
        execution: payload["execution"].to_s[/\AWSE-[0-9a-f]{24}\z/]
      }.compact
    end

    def send_json(value, event: nil, trace: false, **fields)
      started = monotonic_time
      sent = @driver_mutex.synchronize { @driver.text(JSON.generate(value)) unless @closed }
      duration_ms = elapsed_ms(started)
      if duration_ms >= SLOW_MILLISECONDS
        log_event("slow_frame_send", level: :warn, frame: value.fetch("type"), duration_ms:)
      end
      log_event(event, trace: trace && sent && !@closed, sent: !!sent && !@closed, duration_ms:, **fields) if event
      sent
    end

    def database(&block)
      Rails.application.executor.wrap { ActiveRecord::Base.uncached(&block) }
    end

    def close!(reason, **fields)
      @close_mutex.synchronize do
        return if @closed
        @closed = true
      end
      begin
        now = monotonic_time
        log_event("connection_closed", reason:, duration_ms: elapsed_ms(@opened_at, now),
          liveness_age_ms: elapsed_ms(@last_pong, now), matched_pong_age_ms: elapsed_ms(@last_matched_pong, now),
          heartbeat_age_ms: elapsed_ms(@last_heartbeat, now), last_rtt_ms: @last_rtt_ms, **fields)
      ensure
        @io&.close
      end
    rescue IOError, SystemCallError
      nil
    end

    def monotonic_time = Process.clock_gettime(Process::CLOCK_MONOTONIC)

    def elapsed_ms(started, now = monotonic_time)
      ((now - started) * 1000).round if started
    end

    def log_event(event, level: :info, trace: false, **fields)
      return if trace && !@trace

      values = { event:, connection_id: @connection_id, agent: @agent_ref, generation: @generation }.merge(fields)
      Rails.logger.public_send(level, "remote_agent_wss #{JSON.generate(values)}")
    end
  end
end
