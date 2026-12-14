const assert = require('node:assert/strict');
const { execFileSync } = require('node:child_process');
const { randomUUID } = require('node:crypto');
const test = require('node:test');
const { chromium } = require('playwright');

const baseURL = process.env.SEATLOCK_E2E_URL || 'http://127.0.0.1:8082';
const mobile = process.env.SEATLOCK_E2E_MOBILE === '1';
const organizerEmail = process.env.ADMIN_EMAIL;
const organizerPassword = process.env.ADMIN_PASSWORD;
const viewport = mobile ? { width: 390, height: 844 } : { width: 1280, height: 900 };

test('register, log in, reserve a seat, pay and view the issued ticket', { timeout: 180_000 }, async () => {
  const browser = await chromium.launch({ executablePath: process.env.SEATLOCK_E2E_BROWSER });
  const email = 'browser-' + randomUUID() + '@example.com';
  const password = 'SeatLock-browser-test-123';

  try {
    const signup = await browser.newPage({ baseURL });
    await signup.goto('/login.html?signup=1', { waitUntil: 'domcontentloaded' });
    await signup.locator('#name').fill('Browser Test Buyer');
    await signup.locator('#email').fill(email);
    await signup.locator('#password').fill(password);
    await signup.locator('#submit').click();
    await signup.locator('#grid a.ev:not(.soldout)').first().waitFor();
    await signup.close();

    const page = await browser.newPage({ baseURL, viewport });
    await page.goto('/login.html', { waitUntil: 'domcontentloaded' });
    await page.locator('#email').fill(email);
    await page.locator('#password').fill(password);
    await page.locator('#submit').click();
    await page.locator('#grid a.ev:not(.soldout)').first().click();
    await page.locator('#sections button.seat.AVAILABLE').first().click();
    await page.locator(mobile ? '#m-continue' : '#continue').click();
    await page.waitForURL('**/checkout.html?booking=*');
    const pay = page.getByRole('button', { name: /^Pay ₹/ });
    await pay.click();

    await page.getByRole('heading', { name: 'Booking confirmed' }).waitFor();
    await page.getByRole('link', { name: 'View my bookings' }).click();
    await page.getByRole('heading', { name: 'My bookings' }).waitFor();
    await page.locator('.bk .stub img[src^="blob:"]').waitFor();
    assert.equal(await page.locator('.bk .stub').count(), 1);

    if (process.env.SEATLOCK_E2E_RESTART === '1') {
      const code = await page.locator('.bk .stub .code').textContent();
      const command = { stdio: 'inherit', timeout: 150_000 };
      execFileSync('docker', ['compose', 'stop', 'app', 'mysql'], command);
      execFileSync('docker', ['compose', 'up', '-d', '--no-build', '--wait', '--wait-timeout', '120', 'app'], command);
      await page.reload({ waitUntil: 'domcontentloaded' });
      await page.locator('.bk .stub img[src^="blob:"]').waitFor();
      assert.equal(await page.locator('.bk .stub .code').textContent(), code);
    }

    if (organizerEmail || organizerPassword) {
      assert.ok(organizerEmail && organizerPassword, 'Configure both organizer credentials for the check-in test');
      const qrImage = page.locator('.bk .stub img[src^="blob:"]');
      const qrBytes = await qrImage.evaluate(async (image) => {
        const response = await fetch(image.src);
        return Array.from(new Uint8Array(await response.arrayBuffer()));
      });
      assert.ok(qrBytes.length > 0, 'Booking QR image should contain data');
      const ticketCode = await page.locator('.bk .stub .code').textContent();

      await page.goto('/checkin.html', { waitUntil: 'domcontentloaded' });
      await page.getByText(/is not an organizer/).waitFor();
      assert.equal(await page.locator('#scanner').isVisible(), false);

      const scanner = await browser.newPage({ baseURL, viewport });
      await scanner.goto('/checkin.html', { waitUntil: 'domcontentloaded' });
      await scanner.locator('#email').fill(organizerEmail);
      await scanner.locator('#password').fill(organizerPassword);
      await scanner.locator('#login button[type="submit"]').click();
      await scanner.getByText(/^Scanning as /).waitFor();
      await scanner.locator('#photo').setInputFiles({
        name: 'ticket.png',
        mimeType: 'image/png',
        buffer: Buffer.from(qrBytes),
      });
      await scanner.locator('#result.ADMITTED').waitFor();

      await scanner.locator('#code').fill(ticketCode);
      await scanner.locator('#manual button[type="submit"]').click();
      await scanner.locator('#result.ALREADY_USED').waitFor();

      await page.goto('/bookings.html', { waitUntil: 'domcontentloaded' });
      await page.locator('.bk .stub.used .stamp').waitFor();
    }
  } finally {
    await browser.close();
  }
});
