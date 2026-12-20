const { test } = require('node:test');
const assert = require('node:assert/strict');
const { randomUUID } = require('node:crypto');
const { chromium } = require('playwright');

const baseURL = process.env.SEATNOTE_TEST_URL || 'http://127.0.0.1:8082';
const launch = () => chromium.launch({executablePath: process.env.CHROMIUM_PATH || undefined, args:['--no-sandbox']});
async function register(page) {
  await page.goto('/#account?mode=register');
  await page.getByLabel('显示名称').fill('演示买家');
  await page.getByLabel('邮箱').fill(randomUUID()+'@example.test');
  await page.getByLabel('密码').fill('Demo-buyer-Password123');
  await page.getByRole('button',{name:'创建账号'}).click();
  await page.getByRole('link',{name:'查看场次'}).first().waitFor();
}
async function hold(page) {
  await page.getByRole('link',{name:'查看场次'}).first().click();
  const seat = page.getByRole('button',{name:/可选$/}).first();
  const seatName = await seat.getAttribute('aria-label');
  await seat.click();
  await page.getByRole('button',{name:'锁定并结账'}).click();
  await page.waitForURL('**/checkout.html?booking=*');
  await page.getByRole('heading',{name:'已锁座'}).waitFor();
  return seatName;
}
for (const [width,height] of [[1280,900],[390,844]]) {
  test('买家选座、模拟出票，主办方用图片核销 '+width, {timeout:45000}, async() => {
    const browser=await launch();
    try{
      const page=await browser.newPage({baseURL,viewport:{width,height}});
      await register(page);await hold(page);
      await page.getByRole('button',{name:/^模拟支付/}).click();
      await page.getByRole('heading',{name:'已确认'}).waitFor({timeout:12000});
      await page.getByRole('link',{name:'查看我的订单'}).click();
      const qr=page.getByRole('img',{name:'电子票二维码'});
      await qr.waitFor();
      assert.equal(await qr.count(),1);
      const bytes=await qr.evaluate(async node=>Array.from(new Uint8Array(await (await fetch(node.src)).arrayBuffer())));
      assert.ok(bytes.length>40);
      const code=await page.locator('.ticket code').textContent();
      assert.ok(code?.length>4);
      await page.getByRole('link',{name:'工作台'}).click();
      await page.getByText('当前账号没有主办方权限。').waitFor();
      const email=process.env.ADMIN_EMAIL,password=process.env.ADMIN_PASSWORD;
      assert.ok(email && password,'configure a test organizer on this isolated test app');
      const door=await browser.newPage({baseURL,viewport:{width,height}});
      await door.goto('/#account?next=staff');
      await door.getByLabel('邮箱').fill(email);
      await door.getByLabel('密码').fill(password);
      await door.getByRole('button',{name:'登录',exact:true}).click();
      await door.getByLabel('二维码图片').setInputFiles({name:'ticket.png',mimeType:'image/png',buffer:Buffer.from(bytes)});
      await door.getByRole('button',{name:'核销图片'}).click();
      await door.getByText('核销成功',{exact:true}).waitFor();
      await door.getByLabel('票码').fill(code);
      await door.getByRole('button',{name:'核销票码'}).click();
      await door.getByText('已核销',{exact:true}).waitFor();
      await page.getByRole('link',{name:'我的订单'}).click();
      await page.locator('.ticket.used').waitFor();
    } finally{await browser.close();}
  });
}
test('模拟拒付后取消订单并释放座位', {timeout:45000},async()=>{
  const browser=await launch();
  try{
    const page=await browser.newPage({baseURL});
    await register(page);
    const label=await hold(page);
    await page.getByRole('button',{name:'模拟付款失败'}).click();
    await page.getByRole('heading',{name:'已取消'}).waitFor();
    await page.getByRole('link',{name:'场次',exact:true}).click();
    await page.getByRole('link',{name:'查看场次'}).first().click();
    await page.getByRole('button',{name:label,exact:true}).waitFor();
    await page.getByRole('link',{name:'我的订单'}).click();
    await page.getByText('完成付款后，电子票会出现在这里。').waitFor();
  }finally{await browser.close();}
});
