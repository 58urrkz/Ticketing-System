CREATE TABLE IF NOT EXISTS events (
    id BIGINT AUTO_INCREMENT PRIMARY KEY,
    name VARCHAR(200) NOT NULL,
    venue VARCHAR(200) NOT NULL,
    starts_at DATETIME(6) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    queue_enabled BOOLEAN NOT NULL DEFAULT FALSE,
    category VARCHAR(30) NOT NULL DEFAULT 'OTHER',
    INDEX ix_events_start (starts_at, id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS users (
    id BIGINT AUTO_INCREMENT PRIMARY KEY,
    email VARCHAR(254) NOT NULL UNIQUE,
    name VARCHAR(100) NOT NULL,
    password_hash VARCHAR(100) NOT NULL,
    role VARCHAR(20) NOT NULL DEFAULT 'USER' CHECK (role IN ('USER','ADMIN')),
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS bookings (
    id BIGINT AUTO_INCREMENT PRIMARY KEY,
    event_id BIGINT NOT NULL,
    user_id VARCHAR(100) NOT NULL,
    status VARCHAR(20) NOT NULL CHECK (status IN ('HELD','PAYMENT_PENDING','CONFIRMED','CANCELLED','EXPIRED')),
    total_cents BIGINT NOT NULL CHECK (total_cents >= 0),
    expires_at DATETIME(6) NOT NULL,
    idempotency_key VARCHAR(100),
    request_hash CHAR(64),
    customer_name VARCHAR(100),
    customer_email VARCHAR(254),
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    version BIGINT NOT NULL DEFAULT 0,
    FOREIGN KEY (event_id) REFERENCES events(id),
    UNIQUE KEY uq_booking_key (user_id, idempotency_key),
    INDEX ix_booking_expiry (status, expires_at, id),
    INDEX ix_booking_user (user_id, created_at DESC, id DESC)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS seats (
    id BIGINT AUTO_INCREMENT PRIMARY KEY,
    event_id BIGINT NOT NULL,
    section VARCHAR(50) NOT NULL,
    row_label VARCHAR(10) NOT NULL,
    seat_number INT NOT NULL,
    price_cents BIGINT NOT NULL CHECK (price_cents >= 0),
    status VARCHAR(20) NOT NULL DEFAULT 'AVAILABLE',
    booking_id BIGINT,
    hold_expires_at DATETIME(6),
    version BIGINT NOT NULL DEFAULT 0,
    FOREIGN KEY (event_id) REFERENCES events(id),
    FOREIGN KEY (booking_id) REFERENCES bookings(id),
    CONSTRAINT ck_seat_owner CHECK (
        (status = 'AVAILABLE' AND booking_id IS NULL AND hold_expires_at IS NULL) OR
        (status = 'HELD' AND booking_id IS NOT NULL AND hold_expires_at IS NOT NULL) OR
        (status = 'BOOKED' AND booking_id IS NOT NULL AND hold_expires_at IS NULL)
    ),
    UNIQUE KEY uq_seat_position (event_id, section, row_label, seat_number),
    INDEX ix_seat_status (event_id, status)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS booking_seats (
    booking_id BIGINT NOT NULL,
    seat_id BIGINT NOT NULL,
    active BOOLEAN NOT NULL DEFAULT TRUE,
    active_seat_id BIGINT GENERATED ALWAYS AS (CASE WHEN active = 1 THEN seat_id ELSE NULL END) STORED,
    PRIMARY KEY (booking_id, seat_id),
    FOREIGN KEY (booking_id) REFERENCES bookings(id),
    FOREIGN KEY (seat_id) REFERENCES seats(id),
    UNIQUE KEY uq_active_seat (active_seat_id),
    INDEX ix_historical_seat (seat_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS payments (
    id BIGINT AUTO_INCREMENT PRIMARY KEY,
    booking_id BIGINT NOT NULL,
    idempotency_key VARCHAR(100) NOT NULL UNIQUE,
    request_hash CHAR(64) NOT NULL,
    amount_cents BIGINT NOT NULL CHECK (amount_cents >= 0),
    status VARCHAR(20) NOT NULL CHECK (status IN ('PENDING','SUCCEEDED','FAILED')),
    provider_ref VARCHAR(100),
    failure_reason VARCHAR(200),
    payment_token VARCHAR(100) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    successful_booking_id BIGINT GENERATED ALWAYS AS (CASE WHEN status = 'SUCCEEDED' THEN booking_id ELSE NULL END) STORED,
    FOREIGN KEY (booking_id) REFERENCES bookings(id),
    UNIQUE KEY uq_successful_booking (successful_booking_id),
    INDEX ix_pending_payment (status, created_at, id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS stripe_checkouts (
    payment_id BIGINT PRIMARY KEY,
    reference_id VARCHAR(64) NOT NULL UNIQUE,
    currency CHAR(3) NOT NULL,
    return_url VARCHAR(512) NOT NULL,
    session_id VARCHAR(255) UNIQUE,
    checkout_url TEXT,
    intent_id VARCHAR(255) UNIQUE,
    close_after DATETIME(6) NOT NULL,
    next_check_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    review_reason VARCHAR(200),
    FOREIGN KEY (payment_id) REFERENCES payments(id),
    INDEX ix_stripe_check (next_check_at, payment_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS outbox_events (
    id BIGINT AUTO_INCREMENT PRIMARY KEY,
    aggregate_type VARCHAR(50) NOT NULL,
    aggregate_id VARCHAR(100) NOT NULL,
    event_type VARCHAR(100) NOT NULL,
    topic VARCHAR(200) NOT NULL,
    payload JSON NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    published_at DATETIME(6),
    available_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    attempts INT NOT NULL DEFAULT 0,
    last_error VARCHAR(500),
    INDEX ix_outbox_pending (published_at, available_at, id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS processed_messages (
    consumer VARCHAR(100) NOT NULL,
    message_id VARCHAR(100) NOT NULL,
    processed_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (consumer, message_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS notifications (
    id BIGINT AUTO_INCREMENT PRIMARY KEY,
    booking_id BIGINT NOT NULL,
    user_id VARCHAR(100) NOT NULL,
    type VARCHAR(50) NOT NULL,
    message VARCHAR(500) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    email_to VARCHAR(254),
    email_status VARCHAR(20) NOT NULL DEFAULT 'NONE',
    UNIQUE KEY uq_booking_notification (booking_id, type),
    INDEX ix_notification_user (user_id, created_at DESC),
    INDEX ix_notification_email (email_to, created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS tickets (
    id BIGINT AUTO_INCREMENT PRIMARY KEY,
    booking_id BIGINT NOT NULL,
    seat_id BIGINT NOT NULL,
    event_id BIGINT NOT NULL,
    user_id VARCHAR(100) NOT NULL,
    holder_name VARCHAR(100),
    code VARCHAR(64) NOT NULL UNIQUE,
    status VARCHAR(20) NOT NULL DEFAULT 'VALID' CHECK (status IN ('VALID','USED')),
    issued_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    checked_in_at DATETIME(6),
    checked_in_by VARCHAR(100),
    FOREIGN KEY (booking_id) REFERENCES bookings(id),
    FOREIGN KEY (seat_id) REFERENCES seats(id),
    FOREIGN KEY (event_id) REFERENCES events(id),
    UNIQUE KEY uq_ticket_booking_seat (booking_id, seat_id),
    INDEX ix_ticket_user (user_id, issued_at DESC)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;
