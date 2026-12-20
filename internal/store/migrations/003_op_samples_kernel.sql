-- The metrics page reads the samples of one kernel in a range, and the newest minute of one kernel.
-- The primary key starts with the kernel but then names the operation, so it cannot serve either read.
CREATE INDEX op_samples_kernel_minute ON op_samples (kernel, minute);
