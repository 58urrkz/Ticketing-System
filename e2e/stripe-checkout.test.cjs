const assert = require('node:assert/strict');
const test = require('node:test');
const { chromium } = require('playwright');

const baseURL = process.env.SEATLOCK_E2E_URL || 'http://127.0.0.1:8082';
const mobile = process.env.SEATLOCK_E2E_MOBILE === '1';
const hostedURL = 'https://checkout.stripe.com/c/pay/cs_test_browser_fixture';

test('Stripe checkout can be resumed and a withdrawn URL disappears', { timeout: 45_000 }, async () => {
  const browser = await chromium.launch({ executablePath: process.env.SEATLOCK_E2E_BROWSER });
  try {
    const page = await browser.newPage({
      baseURL,
      viewport: mobile ? { width: 390, height: 844 } : { width: 1280, height: 900 },
    });
    const booking = {
      id: 101,
      eventId: 42,
      seats: [{ section: 'Stalls', rowLabel: 'A', seatNumber: 1, priceCents: 50000 }],
      totalCents: 50000,
      expiresAt: new Date(Date.now() + 300_000).toISOString(),
      createdAt: new Date().toISOString(),
    };
    const event = {
      id: booking.eventId,
      name: 'Browser Test Concert',
      venue: 'Test venue',
      category: 'OTHER',
      startsAt: new Date(Date.now() + 86_400_000).toISOString(),
    };
    const checkoutPath = '/checkout.html?booking=101';
    const mockOrigin = new URL(baseURL).origin;
    let status = 'HELD';
    let checkoutUrl = hostedURL;
    let requests = 0;
    let submitted;

    await page.addInitScript((origin) => {
      if (location.origin === origin) {
        localStorage.setItem('seatlock.auth', JSON.stringify({
          token: 'browser-fixture',
          expiresAt: new Date(Date.now() + 600_000).toISOString(),
          user: { name: 'Test attendee', email: 'stripe-fixture@example.test' },
        }));
      }
    }, mockOrigin);
    await page.route(hostedURL, (route) => route.fulfill({
      contentType: 'text/html',
      body: '<h1>Hosted checkout fixture</h1>',
    }));
    await page.route(mockOrigin + '/api/**', async (route) => {
      const request = route.request();
      const path = new URL(request.url()).pathname;
      if (path === '/api/payment-options') return route.fulfill({ json: { stripe: true } });
      if (path === '/api/events/42') return route.fulfill({ json: event });
      if (path === '/api/events') return route.fulfill({ json: [event] });
      if (path === '/api/bookings/101') return route.fulfill({ json: { ...booking, status } });
      if (path === '/api/bookings') return route.fulfill({ json: [{ ...booking, status }] });
      if (path === '/api/tickets') return route.fulfill({ json: [] });
      if (path === '/api/bookings/101/payments' && request.method() === 'POST') {
        requests++;
        submitted = { body: request.postDataJSON(), key: request.headers()['idempotency-key'] };
        status = 'PAYMENT_PENDING';
        return route.fulfill({ status: 202, json: { channel: 'stripe' } });
      }
      if (path === '/api/bookings/101/payment') {
        return route.fulfill({ json: { channel: 'stripe', checkoutUrl } });
      }
      return route.fulfill({ status: 404, json: {} });
    });

    await page.goto(checkoutPath, { waitUntil: 'domcontentloaded' });
    await page.getByRole('button', { name: 'Pay with Stripe (test)' }).click();
    await page.waitForURL(hostedURL);
    await page.getByRole('heading', { name: 'Hosted checkout fixture' }).waitFor();
    assert.deepEqual(submitted, {
      body: { paymentToken: 'stripe_checkout' },
      key: 'pay-101-stripe_checkout',
    });

    await page.goto(checkoutPath + '&stripe=cancel', { waitUntil: 'domcontentloaded' });
    const resume = page.getByRole('link', { name: 'Continue to Stripe Checkout' });
    await resume.waitFor();
    assert.equal(await resume.getAttribute('href'), hostedURL);
    await page.goto('/bookings.html', { waitUntil: 'domcontentloaded' });
    await page.getByRole('link', { name: 'View payment status' }).click();
    await resume.waitFor();

    checkoutUrl = null;
    await resume.waitFor({ state: 'hidden', timeout: 4_000 });
    await page.goto(checkoutPath + '&stripe=success', { waitUntil: 'domcontentloaded' });
    await page.getByText('Waiting for Stripe to confirm the test payment.').waitFor();
    assert.equal(await page.getByRole('heading', { name: 'Booking confirmed' }).count(), 0);
    status = 'EXPIRED';
    await page.getByRole('heading', { name: 'Your hold expired', level: 1 }).waitFor();
    assert.equal(requests, 1);
  } finally {
    await browser.close();
  }
});
