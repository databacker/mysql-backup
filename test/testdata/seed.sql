USE tester;

-- Table
CREATE TABLE t1 (
    id INT,
    name VARCHAR(20),
    j JSON,
    d DATE,
    t TIME,
    dt DATETIME,
    ts TIMESTAMP
);

-- Log table for trigger
CREATE TABLE t1_log (
    id INT,
    name VARCHAR(20),
    inserted_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

-- Insert data
INSERT INTO t1 (id, name, j, d, t, dt, ts) VALUES
(1, "John", '{"a":"b"}', "2012-11-01", "00:15:00", "2012-11-01 00:15:00", "2012-11-01 00:15:00"),
(2, "Jill", '{"c":true}', "2012-11-02", "00:16:00", "2012-11-02 00:16:00", "2012-11-02 00:16:00"),
(3, "Sam", '{"d":24}', "2012-11-03", "00:17:00", "2012-11-03 00:17:00", "2012-11-03 00:17:00"),
(4, "Sarah", '{"a":"b"}', "2012-11-04", "00:18:00", "2012-11-04 00:18:00", "2012-11-04 00:18:00");

-- View
CREATE VIEW view1 AS
SELECT id, name FROM t1;

-- Trigger: log inserts into t1
DELIMITER //
CREATE TRIGGER trg_t1_insert
AFTER INSERT ON t1
FOR EACH ROW
BEGIN
    INSERT INTO t1_log (id, name) VALUES (NEW.id, NEW.name);
END;
//
DELIMITER ;

-- Trigger: fill a missing name before insert into t1
DELIMITER //
CREATE TRIGGER trg_t1_default_name
BEFORE INSERT ON t1
FOR EACH ROW
BEGIN
    SET NEW.name = COALESCE(NEW.name, 'unknown');
END;
//
DELIMITER ;

-- Stored Procedure: insert a new person
DELIMITER //
CREATE PROCEDURE add_person(
    IN p_id INT,
    IN p_name VARCHAR(20),
    IN p_json JSON,
    IN p_date DATE,
    IN p_time TIME,
    IN p_datetime DATETIME,
    IN p_timestamp TIMESTAMP
)
BEGIN
    INSERT INTO t1 (id, name, j, d, t, dt, ts)
    VALUES (p_id, p_name, p_json, p_date, p_time, p_datetime, p_timestamp);
END;
//
DELIMITER ;

-- Function: return name length
DELIMITER //
CREATE FUNCTION name_length(p_name VARCHAR(255)) RETURNS INT
DETERMINISTIC
BEGIN
    RETURN CHAR_LENGTH(p_name);
END;
//
DELIMITER ;	
	