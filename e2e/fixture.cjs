const http = require('node:http');
const fs = require('node:fs/promises');
const path = require('node:path');
const { spawn } = require('node:child_process');
const png=Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a/zcAAAAASUVORK5CYII=','base64');
const files=new Set(['/','/checkout.html','/desk.css','/desk.js']);
const accounts=new Map();
const sessions=new Map();
const orders=[];
let orderNo=0;
const product={id:1,name:'潮汐声场',venue:'示例场馆',startsAt:'2031-01-03T12:00:00Z',category:'CONCERT',minPriceCents:83000,availableSeats:24};
const storedSeats=Array.from({length:24},(_,i)=>({id:i+1,section:'A区',rowLabel:'A',seatNumber:i+1,priceCents:83000,status:'AVAILABLE'}));
const json=(res,status,body)=>{res.writeHead(status,{'content-type':'application/json'});res.end(JSON.stringify(body));};
const ticketFor=order=>({id:order.id,bookingId:order.id,code:'DEMO-PASS-'+order.id,status:order.checked?'USED':'VALID',eventName:product.name,venue:product.venue,startsAt:product.startsAt,seat:order.seats[0].seatNumber.toString()});
async function handler(req,res) {
  const url=new URL(req.url,'http://localhost');
  const p=url.pathname;
  const method=req.method;
  const reply=(code,body)=>json(res,code,body);
  const auth=sessions.get(req.headers.authorization?.slice(7));
  if(files.has(p)) {
    const file=p==='/'?'index.html':p.slice(1);
    res.writeHead(200,{'content-type':file.endsWith('.js')?'application/javascript':file.endsWith('.css')?'text/css':'text/html;charset=utf-8'});
    return res.end(await fs.readFile(path.join(__dirname,'../web',file)));
  }
  const parts=[];
  for await(const chunk of req)parts.push(chunk);
  const data=req.headers['content-type']==='application/json'?JSON.parse(Buffer.concat(parts).toString()):{};
  if(p==='/api/events')return reply(200,[{...product,availableSeats:storedSeats.filter(x=>x.status==='AVAILABLE').length}]);
  if(p==='/api/events/1')return reply(200,product);
  if(p==='/api/events/1/seats')return reply(200,storedSeats);
  if(p==='/api/events/1/seats/stream'){
    res.writeHead(200,{'content-type':'text/event-stream'});res.write('event: seats\ndata: '+JSON.stringify(storedSeats)+'\n\n');
    return;
  }
  if(p==='/api/payment-options')return reply(200,{stripe:false});
  if(p==='/api/auth/register'||p==='/api/auth/login'){
    const admin=data.email===process.env.ADMIN_EMAIL && data.password===process.env.ADMIN_PASSWORD;
    if(method==='POST'&&p.endsWith('register'))accounts.set(data.email,{name:data.name,email:data.email,password:data.password});
    const item=accounts.get(data.email);
    if(!admin&&(!item||item.password!==data.password))return reply(401,{detail:'Incorrect synthetic account'});
    const token='fixture:'+data.email;
    const user={id:data.email,name:admin?'主办方':item.name,roles:[admin?'ADMIN':'USER']};
    sessions.set(token,user);return reply(200,{token,user});
  }
  if(!auth)return reply(401,{detail:'Authentication required'});
  if(p==='/api/auth/me')return reply(200,auth);
  if(p==='/api/bookings'&&method==='GET')return reply(200,orders.filter(x=>x.owner===auth.id));
  if(p==='/api/bookings'&&method==='POST'){
    const seats=storedSeats.filter(x=>data.seatIds.includes(x.id));
    if(!seats.length||seats.some(x=>x.status!=='AVAILABLE'))return reply(409,{detail:'Unavailable fixture seat'});
    seats.forEach(x=>x.status='HELD');
    const order={id:++orderNo,eventId:1,owner:auth.id,expiresAt:new Date(Date.now()+600000).toISOString(),status:'HELD',seats,totalCents:83000*seats.length};
    orders.push(order);return reply(201,order);
  }
  const orderMatch=p.match(/^\/api\/bookings\/(\d+)(?:\/(payments?))?$/);
  if(orderMatch){
    const order=orders.find(x=>x.id===Number(orderMatch[1])&&x.owner===auth.id);
    if(!order)return reply(404,{detail:'Not found'});
    if(orderMatch[2]==='payment')return order.payment ? reply(200,order.payment):reply(404,{});
    if(orderMatch[2]==='payments'){
      const declined=data.paymentToken==='tok_fail_demo';
      order.seats.forEach(x=>x.status=declined?'AVAILABLE':'BOOKED');
      order.status=declined?'CANCELLED':'CONFIRMED';
      order.payment={status:declined?'FAILED':'SUCCEEDED'};
      return reply(202,order.payment);
    }
    return reply(200,order);
  }
  if(p==='/api/tickets')return reply(200,orders.filter(x=>x.owner===auth.id&&x.status==='CONFIRMED').map(ticketFor));
  if(/^\/api\/tickets\/\d+\/qr\.png$/.test(p)){res.writeHead(200,{'content-type':'image/png'});return res.end(png);}
  if(p.startsWith('/api/tickets/check-in')){
    const order=p.endsWith('/scan')?orders.findLast(x=>x.status==='CONFIRMED'&&!x.checked):orders.find(x=>ticketFor(x).code===data.code);
    if(!order)return reply(200,{result:'INVALID'});
    if(order.checked)return reply(200,{result:'ALREADY_USED'});
    order.checked=true;return reply(200,{result:'ADMITTED'});
  }
  reply(404,{detail:'Fixture path not found: '+p});
}
const server=http.createServer((req,res)=>handler(req,res).catch(err=>json(res,500,{detail:err.message})));
process.env.ADMIN_EMAIL='fixture-organizer@example.test';
process.env.ADMIN_PASSWORD='Fixture-admin-Password123';
server.listen(0,'127.0.0.1',()=>{
  const child=spawn(process.execPath,['--test','e2e/journey.test.cjs'],{stdio:'inherit',env:{...process.env,SEATNOTE_TEST_URL:'http://127.0.0.1:'+server.address().port,SEATNOTE_HTTP_FIXTURE:'1'}});
  child.on('exit',code=>{server.closeAllConnections();server.close(()=>process.exit(code??1));});
});
