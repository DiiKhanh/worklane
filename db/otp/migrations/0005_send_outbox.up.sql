CREATE TABLE otp_send_replays (
  key_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
  request_id CHAR(36) NOT NULL,
  expires_at DATETIME(6) NOT NULL,
  INDEX idx_send_replays_expiry (expires_at)
) ENGINE=InnoDB;

CREATE TABLE otp_send_outbox (
  request_id CHAR(36) PRIMARY KEY,
  topic VARCHAR(249) CHARACTER SET ascii NOT NULL,
  payload MEDIUMBLOB NOT NULL,
  ready_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
  INDEX idx_send_outbox_ready (ready_at, request_id)
) ENGINE=InnoDB;

CREATE TABLE otp_dispatch_receipts (
  request_id CHAR(36) PRIMARY KEY,
  delivery_log_id BIGINT NULL,
  notified BOOLEAN NOT NULL DEFAULT FALSE
) ENGINE=InnoDB;
