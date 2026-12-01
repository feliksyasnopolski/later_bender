require "json"
require "websocket/driver"

class RemoteAgentWebsocket
  PATH = "/api/remote-agent/stream".freeze
  SUBPROTOCOL = "later-bender-agent-runtime".freeze
  MAX_FRAME = 16 * 1024
  PING_INTERVAL = 5
  PONG_DEADLINE = 15
  CLEANUP_REPLY_DEADLINE = 12
  CLEANUP_RETRY_INTERVAL = 5
  COMMAND_REPLAY_INTERVAL = 30
  TICK = 0.05

  def initialize(app)
    @app = app
  end

  def call(env)
    return @app.call(env) unless env["PATH_INFO"] == PATH

    upgrade(env)
  end

  private

  def upgrade(env)
    return [ 400, {}, [] ] unless WebSocket::Driver.websocket?(env) && env["HTTP_SEC_WEBSOCKET_PROTOCOL"].to_s.split(/\s*,\s*/).include?(SUBPROTOCOL)

    token = env["HTTP_AUTHORIZATION"].to_s[/\ABearer ([0-9a-f]{64})\z/, 1]
    session = RemoteAgentSession.authenticate(token)
    return [ 401, {}, [] ] unless session

    RemoteAgentRuntime.attach!(session, journal_id: env["HTTP_X_REMOTE_AGENT_JOURNAL_ID"])
    Connection.new(env, session).run
    [ -1, {}, [] ]
  rescue RemoteAgentRuntime::Unauthorized, ActiveRecord::RecordNotFound
    [ 401, {}, [] ]
  end

  class Connection
    attr_reader :env, :url

    def initialize(env, session)
      @env = env
      @url = "http://#{env['HTTP_HOST']}#{PATH}"
      @session = session
      @session_id = session.id
      @generation = session.generation
      @journal_id = session.v2_journal_id
      @work = SizedQueue.new(16)
      @responses = SizedQueue.new(16)
      @driver = WebSocket::Driver.rack(self, protocols: [ SUBPROTOCOL ], max_length: MAX_FRAME)
      @driver.on(:message) { |event| receive(event.data) }
      @driver.on(:close) { @stopped = true }
      @driver.on(:error) { @stopped = true }
    end

    def run
      env.fetch("rack.hijack").call
      @io = env.fetch("rack.hijack_io")
      @driver.start
      send_frame({ "type" => "ready", "generation" => @generation, "server_time" => Time.current.iso8601(6), "journal_id" => @journal_id })
      worker = Thread.new { process_work }
      run_socket
    rescue EOFError, IOError, SystemCallError, ThreadError, ClosedQueueError, JSON::ParserError
      # The current generation ends with this socket. Unacknowledged reports
      # replay from the agent journal after the next authentication.
    ensure
      @work.close
      @responses.close
      @io&.close
      disconnect
      worker&.join(1)
    end

    # All driver reads and writes run on the socket thread. A congested socket
    # must release this connection rather than pin the control or DB worker.
    def write(value)
      deadline = monotonic + 1
      offset = 0
      while offset < value.bytesize
        written = @io.write_nonblock(value.byteslice(offset..), exception: false)
        case written
        when :wait_writable, :wait_readable
          timeout = deadline - monotonic
          raise IOError unless timeout.positive? && wait_io(written, timeout)
        else
          offset += written
        end
      end
    end

    private

    def disconnect
      database { RemoteAgentRuntime.disconnect!(RemoteAgentSession.find(@session_id)) }
    rescue ActiveRecord::ActiveRecordError => e
      # The observation deadline still marks last-known running state stale.
      Rails.logger.warn("remote_agent event=disconnect_failed generation=#{@generation} error_class=#{e.class}")
    end

    def run_socket
      last_pong = monotonic
      next_ping = last_pong + PING_INTERVAL
      next_scan = last_pong
      input_frames = []
      until @stopped
        now = monotonic
        break if now - last_pong >= PONG_DEADLINE || @responses.closed?

        if now >= next_ping
          @driver.ping(SecureRandom.hex(8)) do
            last_pong = monotonic
            enqueue(:heartbeat)
          end
          next_ping = now + PING_INTERVAL
        end
        if now >= next_scan && @work.empty? && @responses.empty? && input_frames.empty?
          enqueue(:commands)
          next_scan = now + 0.5
        end
        response = input_frames.shift || pop_response
        if response.is_a?(Array)
          input_frames = response
          response = input_frames.shift
        end
        send_frame(response) if response
        read_frame if wait_io(:wait_readable, TICK)
      end
    end

    def wait_io(direction, timeout)
      direction == :wait_readable ? IO.select([ @io ], nil, nil, timeout) : IO.select(nil, [ @io ], nil, timeout)
    end

    def read_frame
      bytes = @io.read_nonblock(MAX_FRAME, exception: false)
      raise EOFError if bytes.nil?

      @driver.parse(bytes) if bytes.is_a?(String)
    end

    def receive(raw)
      message = JSON.parse(raw)
      raise IOError unless message.is_a?(Hash)

      case message["type"]
      when "report" then enqueue(:report, message)
      when "command_receipt" then enqueue(:claim, message)
      when "output_chunk", "output_end" then enqueue(:output, message)
      when "input_ack" then enqueue(:input_ack, message)
      when "cleanup_result" then enqueue(:cleanup, message)
      when "update_status" then enqueue(:update_status, message)
      when "workspace_operation_result" then enqueue(:workspace_result, message)
      else raise IOError
      end
    end

    def enqueue(type, message = nil)
      @work.push([ type, message ], true)
    end

    def pop_response
      @responses.pop(true)
    rescue ThreadError
      nil
    end

    def process_work
      sent = {}
      workspace_offers = []
      cleanup = nil
      retry_after = {}
      next_update = monotonic
      until @work.closed?
        type, message = @work.pop
        case type
        when :commands
          if env["HTTP_X_REMOTE_AGENT_UPDATE_VERSION"] && monotonic >= next_update
            next_update = monotonic + 2
            target = database { RemoteAgentRuntime.update_target(@session, env["HTTP_X_REMOTE_AGENT_UPDATE_VERSION"]) }
            @responses.push(target, true) if target
          end
          now = monotonic
          sent.delete_if { |_, deadline| now >= deadline }
          commands = database { RemoteAgentRuntime.commands(@session, sent: sent.keys) }
          commands.each do |command|
            @responses.push(command, true)
            id = command.fetch("cancel_command_id") { command.fetch("execution_id") }
            sent[id] = now + COMMAND_REPLAY_INTERVAL
          end
          if commands.size < RemoteAgentRuntime::BATCH_SIZE
            now = monotonic
            raise IOError if cleanup && now >= cleanup.fetch(:deadline)

            unless cleanup
              retry_after.delete_if { |_, deadline| now >= deadline }
              command = database { RemoteAgentRuntime.cleanup_command(@session, skip: retry_after.keys) }
              if command
                cleanup = { command:, deadline: now + CLEANUP_REPLY_DEADLINE }
                @responses.push(command, true)
              end
            end
            input = database { RemoteAgentRuntime.input_commands(@session) }
            @responses.push(input, true) unless input.empty?
            if workspace_offers.size < 8
              operation = database { RemoteAgentWorkspaceOperations.offer(@session, skip: workspace_offers) }
              if operation
                workspace_offers << operation.fetch("operation_id")
                @responses.push(operation, true)
              end
            end
          end
        when :heartbeat
          database { RemoteAgentRuntime.heartbeat!(@session) }
        when :update_status
          database { RemoteAgentRuntime.record_update_status!(@session, message) }
        when :report
          ack = database { RemoteAgentRuntime.ingest(@session, message) }
          @responses.push(ack, true)
        when :claim
          ack = database { RemoteAgentRuntime.accept_claim(@session, message) }
          @responses.push(ack, true)
        when :output
          ack = database { RemoteAgentRuntime.ingest_output(@session, message) }
          @responses.push(ack, true)
        when :input_ack
          database { RemoteAgentRuntime.ingest_input(@session, message) }
        when :cleanup
          database { RemoteAgentRuntime.ingest_cleanup(@session, message, cleanup&.fetch(:command)) }
          retry_after[message.fetch("destroy_command_id")] = monotonic + CLEANUP_RETRY_INTERVAL if message["outcome"] == "pending"
          cleanup = nil
        when :workspace_result
          ack = database { RemoteAgentWorkspaceOperations.result(@session, message) }
          workspace_offers.delete(ack.fetch("operation_id"))
          @responses.push(ack, true)
        end
      end
    rescue RemoteAgentRuntime::Invalid
      @responses.push({ "type" => "report_error", "code" => "invalid_report", "generation" => @generation }, true) unless @responses.closed?
      # Wait for the peer to close after receiving the error, or for its
      # heartbeat deadline. No more mutations are allowed on this connection.
    rescue RemoteAgentRuntime::Unauthorized, ActiveRecord::RecordNotFound, ThreadError, ClosedQueueError
      @responses.close
    rescue StandardError => e
      Rails.logger.warn("remote_agent event=worker_failed generation=#{@generation} error_class=#{e.class}")
      @responses.close
    end

    def send_frame(frame)
      payload = JSON.generate(frame)
      raise IOError if payload.bytesize > MAX_FRAME

      @driver.text(payload)
    end

    def database(&block)
      Rails.application.executor.wrap { ActiveRecord::Base.uncached(&block) }
    end

    def monotonic = Process.clock_gettime(Process::CLOCK_MONOTONIC)
  end
end
