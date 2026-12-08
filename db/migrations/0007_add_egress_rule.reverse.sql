-- keep the table: a node running an older release reverts the migrations it
-- does not know when it starts, and dropping the table there would delete the
-- rules of every node sharing the database; reapplying 0007 then keeps them
SELECT 1;
