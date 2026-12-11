-- AlterTable
ALTER TABLE "Ticket" ADD COLUMN "blockedUntil" DATETIME;
ALTER TABLE "Ticket" ADD COLUMN "blockedUntilReason" TEXT;
ALTER TABLE "Ticket" ADD COLUMN "blockedUntilZone" TEXT;
