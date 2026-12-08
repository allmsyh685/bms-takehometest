INSERT OR IGNORE INTO outlets (id, name, api_token)
VALUES ('OUTLET-001', 'Outlet Simulasi Bimasakti', 'token-outlet-001');

INSERT OR IGNORE INTO bills (id, outlet_id, amount, status) VALUES
    ('BILL-001', 'OUTLET-001', 60000, 'UNPAID'),
    ('BILL-002', 'OUTLET-001', 60000, 'UNPAID');

